// Lightweight resident OpenAI-compatible HTTP ASR server backed by MNN 3.6.2 Llm/Omni.
// Implements:
//   GET  /health
//   POST /v1/audio/transcriptions  (multipart/form-data with "file" WAV field)
//
// Zero external dependencies beyond POSIX sockets + libMNN.so.
// Designed to run inside Fold6 Debian under /data/local/tests/unrestricted/mnn-asr/
// so Android's [unrestricted] linker namespace grants native access to Adreno OpenCL
// and Hexagon CDSP FastRPC/QNN while systemd supervises the service directly.

#include "llm/llm.hpp"
#include <MNN/expr/ExecutorScope.hpp>
#include <MNN/expr/ExprCreator.hpp>

#include <arpa/inet.h>
#include <cctype>
#include <chrono>
#include <climits>
#include <cmath>
#include <csignal>
#include <cstdint>
#include <cstdlib>
#include <cstring>
#include <fstream>
#include <functional>
#include <iomanip>
#include <iostream>
#include <memory>
#include <mutex>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <sstream>
#include <string>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/time.h>
#include <thread>
#include <unistd.h>
#include <vector>

using namespace MNN::Transformer;

namespace {

volatile std::sig_atomic_t g_stop = 0;

void handleSignal(int) {
    g_stop = 1;
}

constexpr size_t kMaxRequestBytes = 16 * 1024 * 1024; // 16 MiB
constexpr size_t kMaxHeaderBytes = 64 * 1024;
constexpr int kTargetSampleRate = 16000;

std::string absolutePath(const std::string& path) {
    char buf[PATH_MAX];
    if (realpath(path.c_str(), buf) != nullptr) {
        return std::string(buf);
    }
    return path;
}

std::string toLower(std::string s) {
    for (char& c : s) {
        c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
    }
    return s;
}

std::string trim(const std::string& s) {
    size_t a = 0;
    while (a < s.size() && std::isspace(static_cast<unsigned char>(s[a]))) {
        ++a;
    }
    size_t b = s.size();
    while (b > a && std::isspace(static_cast<unsigned char>(s[b - 1]))) {
        --b;
    }
    return s.substr(a, b - a);
}

std::string jsonEscape(const std::string& in) {
    std::string out;
    out.reserve(in.size() + 8);
    for (unsigned char c : in) {
        switch (c) {
            case '"': out += "\\\""; break;
            case '\\': out += "\\\\"; break;
            case '\b': out += "\\b"; break;
            case '\f': out += "\\f"; break;
            case '\n': out += "\\n"; break;
            case '\r': out += "\\r"; break;
            case '\t': out += "\\t"; break;
            default:
                if (c < 0x20) {
                    char buf[7];
                    std::snprintf(buf, sizeof(buf), "\\u%04x", c);
                    out += buf;
                } else {
                    out.push_back(static_cast<char>(c));
                }
        }
    }
    return out;
}

std::string stripSpecialTokens(std::string s) {
    const std::vector<std::string> markers = {
        "<|im_end|>", "<|endoftext|>", "<|end|>", "<asr_text>"
    };
    for (const auto& m : markers) {
        size_t pos = 0;
        while ((pos = s.find(m, pos)) != std::string::npos) {
            s.erase(pos, m.size());
        }
    }
    return trim(s);
}

bool readU16LE(const uint8_t* p, uint16_t& v) {
    v = static_cast<uint16_t>(p[0]) | (static_cast<uint16_t>(p[1]) << 8);
    return true;
}

bool readU32LE(const uint8_t* p, uint32_t& v) {
    v = static_cast<uint32_t>(p[0]) |
        (static_cast<uint32_t>(p[1]) << 8) |
        (static_cast<uint32_t>(p[2]) << 16) |
        (static_cast<uint32_t>(p[3]) << 24);
    return true;
}

// Decodes RIFF/WAVE PCM16, PCM32, or IEEE Float32 into mono 16kHz float32 [-1, 1].
bool decodeWavTo16kMono(const std::string& bytes, std::vector<float>& out, double& origDurMs, std::string& err) {
    if (bytes.size() < 44) {
        err = "wav too short";
        return false;
    }
    const auto* data = reinterpret_cast<const uint8_t*>(bytes.data());
    if (std::memcmp(data, "RIFF", 4) != 0 || std::memcmp(data + 8, "WAVE", 4) != 0) {
        err = "missing RIFF/WAVE header";
        return false;
    }

    uint16_t audioFormat = 0;
    uint16_t numChannels = 0;
    uint32_t sampleRate = 0;
    uint16_t bitsPerSample = 0;
    const uint8_t* pcmPtr = nullptr;
    uint32_t pcmSize = 0;
    bool hasFmt = false;

    size_t pos = 12;
    while (pos + 8 <= bytes.size()) {
        const uint8_t* chunkId = data + pos;
        uint32_t chunkSize = 0;
        readU32LE(data + pos + 4, chunkSize);
        pos += 8;
        if (pos + chunkSize > bytes.size()) {
            // Allow truncated final data chunk (some streamers write 0xFFFFFFFF).
            if (std::memcmp(chunkId, "data", 4) == 0) {
                chunkSize = static_cast<uint32_t>(bytes.size() - pos);
            } else {
                break;
            }
        }
        if (std::memcmp(chunkId, "fmt ", 4) == 0 && chunkSize >= 16) {
            readU16LE(data + pos, audioFormat);
            readU16LE(data + pos + 2, numChannels);
            readU32LE(data + pos + 4, sampleRate);
            readU16LE(data + pos + 14, bitsPerSample);
            if (audioFormat == 0xFFFE && chunkSize >= 40) {
                // WAVE_FORMAT_EXTENSIBLE: read SubFormat GUID's first 2 bytes.
                readU16LE(data + pos + 24, audioFormat);
            }
            hasFmt = true;
        } else if (std::memcmp(chunkId, "data", 4) == 0) {
            pcmPtr = data + pos;
            pcmSize = chunkSize;
            break;
        }
        pos += chunkSize + (chunkSize & 1U);
    }

    if (!hasFmt || pcmPtr == nullptr || numChannels == 0 || sampleRate == 0) {
        err = "invalid wav fmt/data chunk";
        return false;
    }

    size_t bytesPerSample = bitsPerSample / 8;
    size_t frameSize = bytesPerSample * numChannels;
    if (bytesPerSample == 0 || frameSize == 0 || pcmSize < frameSize) {
        err = "unsupported wav sample layout";
        return false;
    }
    if (!((audioFormat == 1 && (bitsPerSample == 16 || bitsPerSample == 32)) ||
          (audioFormat == 3 && bitsPerSample == 32))) {
        err = "unsupported wav encoding (expect PCM16/PCM32/F32)";
        return false;
    }

    size_t numFrames = pcmSize / frameSize;
    std::vector<float> mono(numFrames);
    for (size_t i = 0; i < numFrames; ++i) {
        double sum = 0.0;
        const uint8_t* frame = pcmPtr + i * frameSize;
        for (uint16_t ch = 0; ch < numChannels; ++ch) {
            const uint8_t* sp = frame + ch * bytesPerSample;
            if (audioFormat == 1 && bitsPerSample == 16) {
                int16_t s = static_cast<int16_t>(static_cast<uint16_t>(sp[0]) | (static_cast<uint16_t>(sp[1]) << 8));
                sum += static_cast<double>(s) / 32768.0;
            } else if (audioFormat == 1 && bitsPerSample == 32) {
                int32_t s = 0;
                std::memcpy(&s, sp, 4);
                sum += static_cast<double>(s) / 2147483648.0;
            } else {
                float f = 0.0f;
                std::memcpy(&f, sp, 4);
                sum += static_cast<double>(f);
            }
        }
        mono[i] = static_cast<float>(sum / numChannels);
    }

    origDurMs = (static_cast<double>(numFrames) * 1000.0) / static_cast<double>(sampleRate);

    if (sampleRate == static_cast<uint32_t>(kTargetSampleRate)) {
        out = std::move(mono);
        return true;
    }

    double ratio = static_cast<double>(kTargetSampleRate) / static_cast<double>(sampleRate);
    size_t outFrames = static_cast<size_t>(std::llround(static_cast<double>(numFrames) * ratio));
    if (outFrames == 0) {
        err = "resampled wav is empty";
        return false;
    }
    out.resize(outFrames);
    for (size_t i = 0; i < outFrames; ++i) {
        double srcIdx = static_cast<double>(i) / ratio;
        size_t i0 = static_cast<size_t>(srcIdx);
        size_t i1 = std::min(i0 + 1, numFrames - 1);
        double frac = srcIdx - static_cast<double>(i0);
        out[i] = static_cast<float>(mono[i0] * (1.0 - frac) + mono[i1] * frac);
    }
    return true;
}

bool sendAll(int fd, const char* data, size_t len) {
    size_t sent = 0;
    while (sent < len) {
        ssize_t n = ::send(fd, data + sent, len - sent, MSG_NOSIGNAL);
        if (n <= 0) {
            if (n < 0 && errno == EINTR) continue;
            return false;
        }
        sent += static_cast<size_t>(n);
    }
    return true;
}

void sendResponse(int fd, int status, const char* reason, const std::string& contentType, const std::string& body) {
    std::ostringstream oss;
    oss << "HTTP/1.1 " << status << " " << reason << "\r\n"
        << "Content-Type: " << contentType << "\r\n"
        << "Content-Length: " << body.size() << "\r\n"
        << "Connection: close\r\n\r\n"
        << body;
    std::string resp = oss.str();
    sendAll(fd, resp.data(), resp.size());
}

void sendJsonError(int fd, int status, const char* reason, const std::string& message) {
    std::string body = std::string("{\"error\":{\"message\":\"") + jsonEscape(message) + "\"}}";
    sendResponse(fd, status, reason, "application/json", body);
}

bool readHttpRequest(int fd, std::string& method, std::string& target,
                     std::string& contentType, std::string& body, std::string& err) {
    std::string buf;
    buf.reserve(64 * 1024);
    char tmp[16384];
    size_t headerEnd = std::string::npos;

    while (headerEnd == std::string::npos) {
        ssize_t n = ::recv(fd, tmp, sizeof(tmp), 0);
        if (n <= 0) {
            if (n < 0 && errno == EINTR) continue;
            err = "connection closed before headers";
            return false;
        }
        buf.append(tmp, static_cast<size_t>(n));
        headerEnd = buf.find("\r\n\r\n");
        if (headerEnd == std::string::npos && buf.size() > kMaxHeaderBytes) {
            err = "request headers too large";
            return false;
        }
    }

    std::string headerText = buf.substr(0, headerEnd);
    body = buf.substr(headerEnd + 4);

    std::istringstream hs(headerText);
    std::string reqLine;
    if (!std::getline(hs, reqLine)) {
        err = "missing request line";
        return false;
    }
    if (!reqLine.empty() && reqLine.back() == '\r') reqLine.pop_back();
    {
        std::istringstream rs(reqLine);
        std::string version;
        if (!(rs >> method >> target >> version)) {
            err = "malformed request line";
            return false;
        }
    }

    size_t contentLength = 0;
    bool hasContentLength = false;
    bool isChunked = false;
    bool expectContinue = false;
    std::string line;
    while (std::getline(hs, line)) {
        if (!line.empty() && line.back() == '\r') line.pop_back();
        size_t colon = line.find(':');
        if (colon == std::string::npos) continue;
        std::string k = toLower(trim(line.substr(0, colon)));
        std::string v = trim(line.substr(colon + 1));
        if (k == "content-length") {
            char* endp = nullptr;
            unsigned long long cl = std::strtoull(v.c_str(), &endp, 10);
            if (endp == v.c_str() || cl > kMaxRequestBytes) {
                err = "invalid or oversized content-length";
                return false;
            }
            contentLength = static_cast<size_t>(cl);
            hasContentLength = true;
        } else if (k == "content-type") {
            contentType = v;
        } else if (k == "transfer-encoding" && toLower(v).find("chunked") != std::string::npos) {
            isChunked = true;
        } else if (k == "expect" && toLower(v).find("100-continue") != std::string::npos) {
            expectContinue = true;
        }
    }

    if (expectContinue) {
        const char* cont = "HTTP/1.1 100 Continue\r\n\r\n";
        sendAll(fd, cont, std::strlen(cont));
    }

    if (hasContentLength) {
        while (body.size() < contentLength) {
            ssize_t n = ::recv(fd, tmp, std::min(sizeof(tmp), contentLength - body.size()), 0);
            if (n <= 0) {
                if (n < 0 && errno == EINTR) continue;
                err = "connection closed before body complete";
                return false;
            }
            body.append(tmp, static_cast<size_t>(n));
        }
        if (body.size() > contentLength) body.resize(contentLength);
    } else if (isChunked) {
        std::string raw = std::move(body);
        body.clear();
        size_t pos = 0;
        while (true) {
            size_t lineEnd = raw.find("\r\n", pos);
            while (lineEnd == std::string::npos) {
                ssize_t n = ::recv(fd, tmp, sizeof(tmp), 0);
                if (n <= 0) {
                    if (n < 0 && errno == EINTR) continue;
                    err = "truncated chunked encoding";
                    return false;
                }
                raw.append(tmp, static_cast<size_t>(n));
                if (raw.size() > kMaxRequestBytes) {
                    err = "chunked body too large";
                    return false;
                }
                lineEnd = raw.find("\r\n", pos);
            }
            std::string sizeStr = raw.substr(pos, lineEnd - pos);
            size_t semi = sizeStr.find(';');
            if (semi != std::string::npos) sizeStr.resize(semi);
            unsigned long chunkLen = std::strtoul(sizeStr.c_str(), nullptr, 16);
            pos = lineEnd + 2;
            if (chunkLen == 0) break;
            if (body.size() + chunkLen > kMaxRequestBytes) {
                err = "chunked body too large";
                return false;
            }
            while (raw.size() < pos + chunkLen + 2) {
                ssize_t n = ::recv(fd, tmp, sizeof(tmp), 0);
                if (n <= 0) {
                    if (n < 0 && errno == EINTR) continue;
                    err = "truncated chunk data";
                    return false;
                }
                raw.append(tmp, static_cast<size_t>(n));
            }
            body.append(raw, pos, chunkLen);
            pos += chunkLen + 2;
        }
    }
    return true;
}

bool extractMultipartFile(const std::string& contentType, const std::string& body,
                          std::string& fileData, std::string& err) {
    std::string lowerCT = toLower(contentType);
    size_t bpos = lowerCT.find("boundary=");
    if (bpos == std::string::npos) {
        err = "missing multipart boundary";
        return false;
    }
    std::string boundary = contentType.substr(bpos + 9);
    size_t semi = boundary.find(';');
    if (semi != std::string::npos) boundary.resize(semi);
    boundary = trim(boundary);
    if (boundary.size() >= 2 && boundary.front() == '"' && boundary.back() == '"') {
        boundary = boundary.substr(1, boundary.size() - 2);
    }
    if (boundary.empty()) {
        err = "empty multipart boundary";
        return false;
    }

    const std::string delim = "--" + boundary;
    size_t pos = body.find(delim);
    while (pos != std::string::npos) {
        pos += delim.size();
        if (pos + 2 <= body.size() && body.compare(pos, 2, "--") == 0) {
            break;
        }
        if (pos + 2 <= body.size() && body.compare(pos, 2, "\r\n") == 0) {
            pos += 2;
        }
        size_t partHdrEnd = body.find("\r\n\r\n", pos);
        if (partHdrEnd == std::string::npos) break;
        std::string partHdr = toLower(body.substr(pos, partHdrEnd - pos));
        size_t dataStart = partHdrEnd + 4;
        size_t nextDelim = body.find("\r\n" + delim, dataStart);
        if (nextDelim == std::string::npos) {
            nextDelim = body.find(delim, dataStart);
            if (nextDelim == std::string::npos) break;
        }
        if (partHdr.find("name=\"file\"") != std::string::npos ||
            partHdr.find("name=file") != std::string::npos) {
            fileData = body.substr(dataStart, nextDelim - dataStart);
            return true;
        }
        pos = nextDelim;
        if (pos + 2 <= body.size() && body.compare(pos, 2, "\r\n") == 0) {
            pos += 2;
        }
    }
    err = "multipart field 'file' not found";
    return false;
}

struct ServerConfig {
    std::string host = "0.0.0.0";
    int port = 18090;
    std::string modelConfig;
    std::string cacheDir;
    std::string warmupWav;
    int maxNewTokens = 128;
    bool runTuning = true;
};

struct InferenceResult {
    std::string text;
    double wallMs = 0.0;
    double audioDurMs = 0.0;
    double audioMs = 0.0;
    double prefillMs = 0.0;
    double decodeMs = 0.0;
    int promptTokens = 0;
    int decodeTokens = 0;
    bool ok = false;
    std::string err;
};

class AsrEngine {
public:
    explicit AsrEngine(const ServerConfig& cfg) : cfg_(cfg) {}

    bool init() {
        llm_.reset(Llm::createLLM(cfg_.modelConfig));
        if (!llm_) {
            std::cerr << "[mnn-asr] Llm::createLLM failed for " << cfg_.modelConfig << std::endl;
            return false;
        }
        std::string tmpDir = cfg_.cacheDir;
        if (tmpDir.empty()) {
            std::ostringstream oss;
            oss << "tmp_" << std::hex << std::hash<std::string>()(absolutePath(cfg_.modelConfig));
            tmpDir = oss.str();
        }
        llm_->set_config("{\"tmp_path\":\"" + jsonEscape(tmpDir) + "\",\"async\":false}");
        auto t0 = std::chrono::steady_clock::now();
        if (!llm_->load()) {
            std::cerr << "[mnn-asr] llm->load() failed" << std::endl;
            return false;
        }
        auto t1 = std::chrono::steady_clock::now();
        activation_ = llm_->getExecutor()->activte();
        if (cfg_.runTuning) {
            std::cout << "[mnn-asr] tuning OP_ENCODER_NUMBER..." << std::endl;
            llm_->tuning(OP_ENCODER_NUMBER, {1, 5, 10, 20, 30, 50, 100});
        }
        auto t2 = std::chrono::steady_clock::now();
        std::cout << "[mnn-asr] loaded in "
                  << std::chrono::duration<double, std::milli>(t1 - t0).count() << " ms, tuned in "
                  << std::chrono::duration<double, std::milli>(t2 - t1).count() << " ms, cache=" << tmpDir
                  << std::endl;

        if (!cfg_.warmupWav.empty()) {
            std::ifstream fs(cfg_.warmupWav, std::ios::binary);
            if (fs.is_open()) {
                std::string bytes((std::istreambuf_iterator<char>(fs)), std::istreambuf_iterator<char>());
                std::vector<float> pcm;
                double durMs = 0.0;
                std::string err;
                if (decodeWavTo16kMono(bytes, pcm, durMs, err)) {
                    auto wr = transcribe(pcm, durMs);
                    std::cout << "[mnn-asr] warmup ok=" << wr.ok << " wall=" << wr.wallMs
                              << "ms audio=" << wr.audioMs << "ms prefill=" << wr.prefillMs
                              << "ms decode=" << wr.decodeMs << "ms text=\"" << wr.text << "\"" << std::endl;
                } else {
                    std::cerr << "[mnn-asr] warmup wav decode failed: " << err << std::endl;
                }
            }
        }
        return true;
    }

    InferenceResult transcribe(const std::vector<float>& pcm, double audioDurMs) {
        InferenceResult res;
        res.audioDurMs = audioDurMs;
        if (pcm.empty()) {
            res.err = "empty audio";
            return res;
        }

        std::lock_guard<std::mutex> lock(mu_);
        MNN::Express::ExecutorScope scope(llm_->getExecutor());
        auto t0 = std::chrono::steady_clock::now();

        llm_->reset();
        auto waveVar = MNN::Express::_Const(
            pcm.data(), {static_cast<int>(pcm.size())}, MNN::Express::NCHW, halide_type_of<float>());

        MultimodalPrompt mp;
        mp.prompt_template = "<audio>utt</audio>";
        PromptAudioPart part;
        part.waveform = waveVar;
        mp.audios["utt"] = std::move(part);

        std::ostringstream out;
        llm_->response(mp, &out, nullptr, cfg_.maxNewTokens);

        auto t1 = std::chrono::steady_clock::now();
        const LlmContext* ctx = llm_->getContext();
        res.wallMs = std::chrono::duration<double, std::milli>(t1 - t0).count();
        res.audioMs = static_cast<double>(ctx->audio_us) / 1000.0;
        res.prefillMs = static_cast<double>(ctx->prefill_us) / 1000.0;
        res.decodeMs = static_cast<double>(ctx->decode_us) / 1000.0;
        res.promptTokens = ctx->prompt_len;
        res.decodeTokens = ctx->gen_seq_len;

        if (ctx->status == LlmStatus::INTERNAL_ERROR) {
            res.err = "mnn internal error";
            return res;
        }
        res.text = stripSpecialTokens(out.str());
        if (res.text.empty() && !ctx->generate_str.empty()) {
            res.text = stripSpecialTokens(ctx->generate_str);
        }
        res.ok = true;
        return res;
    }

private:
    ServerConfig cfg_;
    std::unique_ptr<Llm> llm_;
    std::shared_ptr<MNN::Express::Executor::Activation> activation_;
    std::mutex mu_;
};

void printUsage(const char* prog) {
    std::cout << "Usage: " << prog << " --config <config.json> [options]\n"
              << "  --host <addr>         Listen host (default: 0.0.0.0)\n"
              << "  --port <port>         Listen port (default: 18090)\n"
              << "  --cache-dir <dir>     Persistent MNN OpenCL/QNN cache directory\n"
              << "  --warmup-wav <path>   Optional WAV file to run once on startup\n"
              << "  --max-tokens <n>      Max new tokens per utterance (default: 128)\n"
              << "  --no-tuning           Skip OP_ENCODER_NUMBER tuning\n";
}

bool parseArgs(int argc, char* argv[], ServerConfig& cfg) {
    for (int i = 1; i < argc; ++i) {
        std::string a = argv[i];
        auto needVal = [&](const char* flag) -> const char* {
            if (i + 1 >= argc) {
                std::cerr << "missing value for " << flag << std::endl;
                return nullptr;
            }
            return argv[++i];
        };
        if (a == "--config") {
            const char* v = needVal("--config"); if (!v) return false; cfg.modelConfig = v;
        } else if (a == "--host") {
            const char* v = needVal("--host"); if (!v) return false; cfg.host = v;
        } else if (a == "--port") {
            const char* v = needVal("--port"); if (!v) return false; cfg.port = std::atoi(v);
        } else if (a == "--cache-dir") {
            const char* v = needVal("--cache-dir"); if (!v) return false; cfg.cacheDir = v;
        } else if (a == "--warmup-wav") {
            const char* v = needVal("--warmup-wav"); if (!v) return false; cfg.warmupWav = v;
        } else if (a == "--max-tokens") {
            const char* v = needVal("--max-tokens"); if (!v) return false; cfg.maxNewTokens = std::atoi(v);
        } else if (a == "--no-tuning") {
            cfg.runTuning = false;
        } else if (a == "-h" || a == "--help") {
            printUsage(argv[0]);
            std::exit(0);
        } else {
            std::cerr << "unknown arg: " << a << std::endl;
            return false;
        }
    }
    if (cfg.modelConfig.empty() || cfg.port <= 0 || cfg.port > 65535 || cfg.maxNewTokens <= 0) {
        printUsage(argv[0]);
        return false;
    }
    return true;
}

void handleClient(int fd, AsrEngine& engine) {
    timeval tv{};
    tv.tv_sec = 30;
    tv.tv_usec = 0;
    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));
    int one = 1;
    setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one));

    std::string method, target, contentType, body, err;
    if (!readHttpRequest(fd, method, target, contentType, body, err)) {
        sendJsonError(fd, 400, "Bad Request", err);
        ::close(fd);
        return;
    }

    std::string path = target;
    size_t qpos = path.find('?');
    if (qpos != std::string::npos) path.resize(qpos);

    if (method == "GET" && (path == "/health" || path == "/healthz")) {
        sendResponse(fd, 200, "OK", "application/json",
                     "{\"status\":\"ok\",\"engine\":\"mnn-qwen3-asr\",\"loaded\":true}");
        ::close(fd);
        return;
    }

    if (method == "POST" && path == "/v1/audio/transcriptions") {
        std::string wavBytes;
        if (!extractMultipartFile(contentType, body, wavBytes, err)) {
            sendJsonError(fd, 400, "Bad Request", err);
            ::close(fd);
            return;
        }
        std::vector<float> pcm;
        double durMs = 0.0;
        if (!decodeWavTo16kMono(wavBytes, pcm, durMs, err)) {
            sendJsonError(fd, 400, "Bad Request", err);
            ::close(fd);
            return;
        }
        InferenceResult res = engine.transcribe(pcm, durMs);
        if (!res.ok) {
            sendJsonError(fd, 500, "Internal Server Error", res.err);
            ::close(fd);
            return;
        }
        double rtf = (res.audioDurMs > 0.0) ? (res.wallMs / res.audioDurMs) : 0.0;
        std::ostringstream js;
        js << std::fixed << std::setprecision(3)
           << "{\"text\":\"" << jsonEscape(res.text) << "\","
           << "\"timing\":{"
           << "\"wall_ms\":" << res.wallMs << ","
           << "\"audio_duration_ms\":" << res.audioDurMs << ","
           << "\"rtf\":" << rtf << ","
           << "\"audio_ms\":" << res.audioMs << ","
           << "\"prefill_ms\":" << res.prefillMs << ","
           << "\"decode_ms\":" << res.decodeMs << ","
           << "\"prompt_tokens\":" << res.promptTokens << ","
           << "\"decode_tokens\":" << res.decodeTokens
           << "}}";
        std::cout << "[mnn-asr] " << std::fixed << std::setprecision(1)
                  << res.audioDurMs << "ms -> " << res.wallMs << "ms"
                  << " (audio=" << res.audioMs << " prefill=" << res.prefillMs
                  << " decode=" << res.decodeMs << " rtf=" << std::setprecision(3) << rtf
                  << " tok=" << res.promptTokens << "+" << res.decodeTokens
                  << ") \"" << res.text << "\"" << std::endl;
        sendResponse(fd, 200, "OK", "application/json", js.str());
        ::close(fd);
        return;
    }

    sendJsonError(fd, 404, "Not Found", "unsupported endpoint");
    ::close(fd);
}

} // namespace

int main(int argc, char* argv[]) {
    std::signal(SIGPIPE, SIG_IGN);
    std::signal(SIGINT, handleSignal);
    std::signal(SIGTERM, handleSignal);

    ServerConfig cfg;
    if (!parseArgs(argc, argv, cfg)) {
        return 2;
    }

    AsrEngine engine(cfg);
    if (!engine.init()) {
        return 1;
    }

    int srv = ::socket(AF_INET, SOCK_STREAM, 0);
    if (srv < 0) {
        std::perror("socket");
        return 1;
    }
    int yes = 1;
    setsockopt(srv, SOL_SOCKET, SO_REUSEADDR, &yes, sizeof(yes));

    sockaddr_in addr{};
    addr.sin_family = AF_INET;
    addr.sin_port = htons(static_cast<uint16_t>(cfg.port));
    if (::inet_pton(AF_INET, cfg.host.c_str(), &addr.sin_addr) != 1) {
        std::cerr << "[mnn-asr] invalid bind address: " << cfg.host << std::endl;
        ::close(srv);
        return 1;
    }
    if (::bind(srv, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) != 0) {
        std::perror("bind");
        ::close(srv);
        return 1;
    }
    if (::listen(srv, 16) != 0) {
        std::perror("listen");
        ::close(srv);
        return 1;
    }

    std::cout << "[mnn-asr] listening on http://" << cfg.host << ":" << cfg.port << std::endl;

    while (!g_stop) {
        fd_set rfds;
        FD_ZERO(&rfds);
        FD_SET(srv, &rfds);
        timeval tv{};
        tv.tv_sec = 0;
        tv.tv_usec = 250000;
        int ret = ::select(srv + 1, &rfds, nullptr, nullptr, &tv);
        if (ret < 0) {
            if (errno == EINTR) continue;
            break;
        }
        if (ret == 0) continue;
        sockaddr_in cli{};
        socklen_t clen = sizeof(cli);
        int fd = ::accept(srv, reinterpret_cast<sockaddr*>(&cli), &clen);
        if (fd < 0) {
            if (errno == EINTR) continue;
            break;
        }
        // Handle sequentially or detach; inference is mutex-serialized so a short thread handles I/O cleanly.
        std::thread(handleClient, fd, std::ref(engine)).detach();
    }

    std::cout << "[mnn-asr] shutting down" << std::endl;
    ::close(srv);
    return 0;
}
