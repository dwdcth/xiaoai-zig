package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"yinxiang/server-go/internal/gateway"
)

type stepResult struct {
	Name   string
	Status string // PASS | FAIL | PENDING
	Detail string
}

var urlExtractRe = regexp.MustCompile(`http://127\.0\.0\.1:\d+/file/[^\s'"]+`)

func main() {
	oxSmokeFlag := flag.String("ox-smoke", "", "optional path to ox-smoke binary (defaults to repo zig-out/bin/ox-smoke)")
	timeoutFlag := flag.Duration("timeout", 60*time.Second, "overall e2e timeout")
	phase1Flag := flag.Bool("phase1", true, "run phase 1 (ox-smoke + Go mock server pipeline)")
	phase2Flag := flag.Bool("phase2", false, "run phase 2 harness (real Zig client or skeleton PENDING)")
	phase2SelftestFlag := flag.Bool("phase2-selftest", false, "exercise phase 2 assertions with built-in simulated peer")
	zigClientFlag := flag.String("zig-client", "", "path to real Zig client binary for phase 2")
	zigArgsFlag := flag.String("zig-args", "-c {config} --ox-only", "extra args template for -zig-client ({url1},{url2},{config},{web_port},{kws_log},{instruction_log},{tmp_dir})")
	zigWebURLFlag := flag.String("zig-web-url", "", "optional Zig client web UI URL for /api/status ox_play_frames check")
	kwsLogFlag := flag.String("kws-log", "", "kws.log path for phase 2 (defaults to /tmp/open-xiaoai/kws.log)")
	instrLogFlag := flag.String("instruction-log", "", "instruction.log path for phase 2 (defaults to /tmp/mico_aivs_lab/instruction.log)")
	switchKeywordsFlag := flag.String("switch-keywords", "小智模式,对话模式", "comma-separated switch keywords for phase 2")
	noZigLaunchFlag := flag.Bool("no-zig-launch", false, "start phase 2 servers and wait for external/on-device Zig client")
	listenHostFlag := flag.String("listen-host", "127.0.0.1", "listen host for phase 2 servers (use 0.0.0.0 for LAN device)")
	advertiseHostFlag := flag.String("advertise-host", "", "advertised host for phase 2 WS/music URLs")
	reportJSONFlag := flag.String("report-json", "", "optional path to write JSON step results")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeoutFlag)
	defer cancel()

	var results []stepResult
	record := func(name, status, detail string) {
		results = append(results, stepResult{Name: name, Status: status, Detail: detail})
		fmt.Printf("[%s] %s — %s\n", status, name, detail)
	}

	if *phase1Flag {
		runPhase1(ctx, *oxSmokeFlag, record)
	}

	if *phase2Flag || *phase2SelftestFlag {
		p2 := runPhase2(ctx, phase2Config{
			ZigClient:      strings.TrimSpace(*zigClientFlag),
			ZigArgs:        *zigArgsFlag,
			ZigWebURL:      strings.TrimSpace(*zigWebURLFlag),
			KwsLog:         strings.TrimSpace(*kwsLogFlag),
			InstructionLog: strings.TrimSpace(*instrLogFlag),
			SwitchKeywords: *switchKeywordsFlag,
			NoZigLaunch:    *noZigLaunchFlag,
			ListenHost:     strings.TrimSpace(*listenHostFlag),
			AdvertiseHost:  strings.TrimSpace(*advertiseHostFlag),
			SelfTest:       *phase2SelftestFlag,
		})
		for _, r := range p2 {
			record(r.Name, r.Status, r.Detail)
		}
	} else if *phase1Flag {
		// Pending items waiting for Charlie's Zig client completion / Phase 2 run.
		record("TTS 下行 play Stream（原始PCM）", "PENDING", "服务端当前走设备端 tts_play.sh 而非内置 TTS PCM 合成；二阶段骨架已就绪（-phase2 -zig-client）")
		record("music start_play 原始PCM RPC", "PENDING", "当前 music 模块通过 run_shell 调用 mediaplayer player_play_url 播本地 HTTP 音频；二阶段骨架已就绪（-phase2 -zig-client）")
		record("ox-smoke -switch 切换指令", "PENDING", "等待 Charlie 的真 Zig 客户端集成落地后使用 -phase2 -zig-client 补跑全链路")
	}

	if p := strings.TrimSpace(*reportJSONFlag); p != "" {
		if b, err := json.MarshalIndent(results, "", "  "); err == nil {
			_ = os.WriteFile(p, b, 0o644)
		}
	}

	failed := 0
	passed := 0
	pending := 0
	for _, r := range results {
		switch r.Status {
		case "PASS":
			passed++
		case "FAIL":
			failed++
		case "PENDING":
			pending++
		}
	}
	fmt.Printf("\nSummary: PASS=%d FAIL=%d PENDING=%d\n", passed, failed, pending)
	if failed > 0 {
		os.Exit(1)
	}
}

func runPhase1(ctx context.Context, oxSmokeFlag string, record func(name, status, detail string)) {
	serverDir, err := os.Getwd()
	if err != nil {
		fatalf("getwd: %v", err)
	}
	repoRoot := filepath.Dir(serverDir)
	if _, err := os.Stat(filepath.Join(serverDir, "go.mod")); err != nil {
		fatalf("run this tool from server-go directory: %v", err)
	}

	oxSmokePath := strings.TrimSpace(oxSmokeFlag)
	if oxSmokePath == "" {
		cand := filepath.Join(repoRoot, "zig-out", "bin", "ox-smoke")
		if _, err := os.Stat(cand); err == nil {
			oxSmokePath = cand
		}
	}

	tmpDir, err := os.MkdirTemp("", "yinxiang-e2e-*")
	if err != nil {
		fatalf("mkdtemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	musicDir := filepath.Join(tmpDir, "music")
	if err := os.MkdirAll(musicDir, 0o755); err != nil {
		fatalf("mkdir music: %v", err)
	}
	if err := writeTinyWAV(filepath.Join(musicDir, "晴天.wav"), 16000, 16000*2); err != nil {
		fatalf("write test wav: %v", err)
	}

	wsPort := freePort()
	musicPort := freePort()
	binPath := filepath.Join(tmpDir, "server")
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	memDBPath := filepath.Join(tmpDir, "e2e_mem.db")
	stateDBPath := filepath.Join(tmpDir, "e2e_music_state.db")

	cfgYAML := fmt.Sprintf(`server:
  host: "127.0.0.1"
  port: %d
auth:
  users:
    - username: "e2e"
      password: "secret"
llm:
  provider: "echo"
memory:
  enabled: true
  db_path: %q
  facts_max_in_prompt: 10
admin:
  enabled: true
weather:
  enabled: true
  default_city: "北京"
  timeout_sec: 5
music:
  enabled: true
  dirs:
    - %q
  http:
    port: %d
    base_url: "http://127.0.0.1:%d"
  search:
    index_file: %q
    dir_watch_interval_sec: 0
  history:
    file: %q
    music_file: %q
    favorites_file: %q
    state_db: %q
  commands:
    abort_xiaoai_on_play: false
  player:
    status_poll_sec: 0
greeting: ""
reply_prefix: ""
error_message: "出错了"
call_ai_keywords:
  - "请"
  - "你"
interrupt:
  keywords:
    - "闭嘴"
    - "停止"
  match_mode: "prefix"
  kws_interrupt: true
`, wsPort, memDBPath, musicDir, musicPort, musicPort,
		filepath.Join(tmpDir, "idx.json"),
		filepath.Join(tmpDir, "story.json"),
		filepath.Join(tmpDir, "music_hist.json"),
		filepath.Join(tmpDir, "fav.json"),
		stateDBPath)

	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		fatalf("write config: %v", err)
	}

	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "./cmd/server")
	buildCmd.Dir = serverDir
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		fatalf("go build server failed: %v\n%s", err, string(out))
	}

	srvCmd := exec.CommandContext(ctx, binPath, "-config", cfgPath, "-watch-interval", "0s")
	var srvLogs bytes.Buffer
	srvCmd.Stdout = &srvLogs
	srvCmd.Stderr = &srvLogs
	if err := srvCmd.Start(); err != nil {
		fatalf("start server: %v", err)
	}
	defer func() {
		_ = srvCmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() {
			_ = srvCmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = srvCmd.Process.Kill()
			<-done
		}
	}()

	baseHTTP := fmt.Sprintf("http://127.0.0.1:%d", wsPort)
	if err := waitHealth(ctx, baseHTTP+"/healthz"); err != nil {
		fatalf("server not ready: %v\nlogs:\n%s", err, srvLogs.String())
	}

	// Step 0: Admin Basic Auth & echo provider verification.
	unauthStatus, _ := httpStatus(baseHTTP+"/admin/api/status", "", "")
	authStatus, authBody := httpStatus(baseHTTP+"/admin/api/status", "e2e", "secret")
	if unauthStatus == http.StatusUnauthorized && authStatus == http.StatusOK && strings.Contains(authBody, `"echo"`) {
		record("Echo模式与Admin BasicAuth", "PASS", "未认证401，认证200且provider=echo")
	} else {
		record("Echo模式与Admin BasicAuth", "FAIL", fmt.Sprintf("unauth=%d auth=%d body=%s", unauthStatus, authStatus, authBody))
	}

	// Phase A: Real Zig ox-smoke client (handshake + Basic Auth + get_version + bare record Stream).
	if oxSmokePath == "" {
		record("ox-smoke 握手与BasicAuth", "PENDING", "未找到 ox-smoke 可执行文件")
		record("ox-smoke get_version RPC", "PENDING", "未找到 ox-smoke 可执行文件")
		record("ox-smoke 上行 record Stream 裸格式", "PENDING", "未找到 ox-smoke 可执行文件")
	} else {
		wsAuthURL := fmt.Sprintf("ws://127.0.0.1:%d/?u=e2e&p=secret", wsPort)
		smokeCtx, smokeCancel := context.WithTimeout(ctx, 10*time.Second)
		smokeCmd := exec.CommandContext(smokeCtx, oxSmokePath, wsAuthURL, "--seconds", "1", "--send-stream")
		smokeOutBytes, smokeErr := smokeCmd.CombinedOutput()
		smokeCancel()
		smokeOut := string(smokeOutBytes)

		// Verify unauthenticated WS dial rejected with 401.
		_, wsResp, wsDialErr := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/", wsPort), nil)
		unauthWSRejected := wsDialErr != nil && wsResp != nil && wsResp.StatusCode == http.StatusUnauthorized

		if smokeErr == nil && strings.Contains(smokeOut, "101/Accept 校验通过") && unauthWSRejected {
			record("ox-smoke 握手与BasicAuth", "PASS", "未认证WS返回401，ox-smoke 携带query凭据完成101与Accept校验")
		} else {
			record("ox-smoke 握手与BasicAuth", "FAIL", fmt.Sprintf("err=%v unauth401=%v out=%s", smokeErr, unauthWSRejected, trimLog(smokeOut)))
		}

		if strings.Contains(smokeOut, "get_version ->") && strings.Contains(smokeOut, `"1.0.0"`) {
			record("ox-smoke get_version RPC", "PASS", "收到服务端返回版本 1.0.0")
		} else {
			record("ox-smoke get_version RPC", "FAIL", trimLog(smokeOut))
		}

		time.Sleep(150 * time.Millisecond)
		health, herr := fetchHealth(baseHTTP + "/healthz")
		recCount := int64(health["record_streams"])
		recBytes := int64(health["record_bytes"])
		if herr == nil && strings.Contains(smokeOut, "tag=record 2880B") && recCount >= 3 && recBytes >= 8640 {
			record("ox-smoke 上行 record Stream 裸格式", "PASS", fmt.Sprintf("ox-smoke发送3帧且服务端实收 %d 帧共 %dB", recCount, recBytes))
		} else {
			record("ox-smoke 上行 record Stream 裸格式", "FAIL", fmt.Sprintf("err=%v record_streams=%d record_bytes=%d", herr, recCount, recBytes))
		}
	}

	// Phase B: Server-side full pipeline check using built-in Go WS test client while Zig client completes remaining hooks.
	phaseB := runServerPipelineWithGoClient(ctx, wsPort, baseHTTP)
	hasFail := false
	for _, r := range phaseB {
		record(r.Name, r.Status, r.Detail)
		if r.Status == "FAIL" {
			hasFail = true
		}
	}
	if strings.Contains(srvLogs.String(), "dispatch binary") {
		record("server-go binary Stream 零解析错误", "FAIL", trimLog(srvLogs.String()))
		hasFail = true
	}
	if hasFail {
		fmt.Printf("\n--- Phase 1 Server Logs ---\n%s\n", srvLogs.String())
	}
}

func runServerPipelineWithGoClient(ctx context.Context, wsPort int, baseHTTP string) []stepResult {
	var out []stepResult
	add := func(name, status, detail string) {
		out = append(out, stepResult{Name: name, Status: status, Detail: detail})
	}

	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/", wsPort), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Basic " + basicAuth("e2e", "secret")}},
	})
	if err != nil {
		add("Go模拟客户端 Chat+Echo+StopTTS+Music", "FAIL", fmt.Sprintf("ws dial: %v", err))
		return out
	}
	defer conn.CloseNow()

	var mu sync.Mutex
	var rpcCmds []string
	var shellScripts []string
	notify := make(chan struct{}, 64)

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			msgType, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			msg, err := gateway.ParseTextMessage(data)
			if err != nil || msg.Request == nil {
				continue
			}
			req := *msg.Request
			mu.Lock()
			rpcCmds = append(rpcCmds, req.Command)
			if req.Command == "run_shell" && req.Payload != nil {
				var script string
				_ = json.Unmarshal(*req.Payload, &script)
				shellScripts = append(shellScripts, script)
			}
			mu.Unlock()

			var resp gateway.Response
			if req.Command == "run_shell" {
				raw := json.RawMessage(`{"stdout":"/tmp/tts/tts_e2e.mp3","stderr":"","exit_code":0}`)
				resp = gateway.Response{ID: req.ID, Data: &raw}
			} else {
				resp = gateway.SuccessResponse()
				resp.ID = req.ID
			}
			if b, err := gateway.MarshalResponse(resp); err == nil {
				_ = conn.Write(ctx, websocket.MessageText, b)
			}
			select {
			case notify <- struct{}{}:
			default:
			}
		}
	}()

	waitFor := func(d time.Duration, pred func() bool) bool {
		dl := time.Now().Add(d)
		for time.Now().Before(dl) {
			if pred() {
				return true
			}
			select {
			case <-notify:
			case <-time.After(30 * time.Millisecond):
			}
		}
		return pred()
	}

	sendInstruction := func(text, speakerID string) error {
		line := fmt.Sprintf(`{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":%q}]}}`, text)
		evBytes, err := gateway.EncodeEvent("instruction", map[string]string{
			"NewLine":    line,
			"speaker_id": speakerID,
		})
		if err != nil {
			return err
		}
		return conn.Write(ctx, websocket.MessageText, evBytes)
	}

	// 1. Trigger chat skill with speaker_id -> echo LLM streaming -> sentence TTS via run_shell.
	if err := sendInstruction("请测试回声链路", "e2e-mom"); err != nil {
		add("chat 技能触发与 echo 流式（Go模拟客户端）", "FAIL", err.Error())
		return out
	}
	gotEcho := waitFor(5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		cnt := 0
		for _, s := range shellScripts {
			if strings.Contains(s, "tts_play.sh") && (strings.Contains(s, "收到：请测试回声链路") || strings.Contains(s, "回声模式")) {
				cnt++
			}
		}
		return cnt >= 2
	})
	_, msgBody := httpStatus(baseHTTP+"/admin/api/messages?speaker_id=e2e-mom", "e2e", "secret")
	if gotEcho && strings.Contains(msgBody, `"provider":"echo"`) && strings.Contains(msgBody, `"speaker_id":"e2e-mom"`) {
		add("chat 技能触发与 echo 流式（Go模拟客户端）", "PASS", "流式分句经 tts_play.sh 下发且说话人 e2e-mom 消息已写入 SQLite")
	} else {
		add("chat 技能触发与 echo 流式（Go模拟客户端）", "FAIL", fmt.Sprintf("gotEcho=%v msgBody=%s", gotEcho, trimLog(msgBody)))
	}

	// 2. Trigger stop_tts interrupt via kws event.
	mu.Lock()
	rpcCmds = nil
	mu.Unlock()
	kwsBytes, _ := gateway.EncodeEvent("kws", map[string]string{"Type": "Keyword", "Keyword": "小爱同学"})
	_ = conn.Write(ctx, websocket.MessageText, kwsBytes)
	gotStopTTS := waitFor(2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range rpcCmds {
			if c == "stop_tts" {
				return true
			}
		}
		return false
	})
	if gotStopTTS {
		add("stop_tts 打断（Go模拟客户端）", "PASS", "kws 事件触发服务端下发 stop_tts RPC 并收到回复")
	} else {
		add("stop_tts 打断（Go模拟客户端）", "FAIL", fmt.Sprintf("cmds=%v", rpcCmds))
	}

	// 3. Wait for background music index refresh, then trigger music play -> player_play_url + HTTP fetch.
	waitFor(2*time.Second, func() bool {
		code, body := httpStatus(baseHTTP+"/admin/api/music/status", "e2e", "secret")
		return code == http.StatusOK && strings.Contains(body, `"indexed_count":1`)
	})
	mu.Lock()
	shellScripts = nil
	mu.Unlock()
	if err := sendInstruction("播放晴天", "e2e-mom"); err != nil {
		add("music 播放本地音频 RPC（Go模拟客户端）", "FAIL", err.Error())
		return out
	}
	var playURL string
	gotMusicRPC := waitFor(6*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range shellScripts {
			if strings.Contains(s, "player_play_url") {
				if m := urlExtractRe.FindString(s); m != "" {
					playURL = m
					return true
				}
			}
		}
		return false
	})
	audioOK := false
	if playURL != "" {
		if resp, err := http.Get(playURL); err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			audioOK = resp.StatusCode == http.StatusOK && len(b) > 44
		}
	}
	if gotMusicRPC && audioOK {
		add("music 播放本地音频 RPC（Go模拟客户端）", "PASS", "服务端下发 player_play_url 且本地测试 WAV 可经 HTTP 200 读取")
	} else {
		add("music 播放本地音频 RPC（Go模拟客户端）", "FAIL", fmt.Sprintf("gotMusicRPC=%v audioOK=%v url=%q", gotMusicRPC, audioOK, playURL))
	}

	return out
}

func waitHealth(ctx context.Context, endpoint string) error {
	client := &http.Client{Timeout: time.Second}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if h, err := fetchHealth(endpoint); err == nil && h["status"] == 1 {
			return nil
		}
		_ = client
		time.Sleep(100 * time.Millisecond)
	}
}

func fetchHealth(endpoint string) (map[string]float64, error) {
	resp, err := http.Get(endpoint)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var raw map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	out := make(map[string]float64, len(raw))
	for k, v := range raw {
		switch tv := v.(type) {
		case float64:
			out[k] = tv
		case string:
			if tv == "ok" {
				out[k] = 1
			}
		}
	}
	return out, nil
}

func httpStatus(endpoint, user, pass string) (int, string) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err.Error()
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func basicAuth(user, pass string) string {
	// Avoid importing encoding/base64 separately by leveraging http.Request.
	req, _ := http.NewRequest(http.MethodGet, "http://localhost", nil)
	req.SetBasicAuth(user, pass)
	return strings.TrimPrefix(req.Header.Get("Authorization"), "Basic ")
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fatalf("listen free port: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func writeTinyWAV(path string, sampleRate, dataLen uint32) error {
	var buf []byte
	byteRate := sampleRate * 2
	buf = append(buf, "RIFF"...)
	buf = binary.LittleEndian.AppendUint32(buf, 36+dataLen)
	buf = append(buf, "WAVE"...)
	buf = append(buf, "fmt "...)
	buf = binary.LittleEndian.AppendUint32(buf, 16)
	buf = binary.LittleEndian.AppendUint16(buf, 1)
	buf = binary.LittleEndian.AppendUint16(buf, 1)
	buf = binary.LittleEndian.AppendUint32(buf, sampleRate)
	buf = binary.LittleEndian.AppendUint32(buf, byteRate)
	buf = binary.LittleEndian.AppendUint16(buf, 2)
	buf = binary.LittleEndian.AppendUint16(buf, 16)
	buf = append(buf, "data"...)
	buf = binary.LittleEndian.AppendUint32(buf, dataLen)
	buf = append(buf, make([]byte, dataLen)...)
	return os.WriteFile(path, buf, 0o644)
}

func trimLog(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "E2E FATAL: "+format+"\n", args...)
	os.Exit(1)
}
