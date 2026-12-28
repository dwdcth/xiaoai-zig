package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"yinxiang/server-go/internal/admin"
	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
	"yinxiang/server-go/internal/memory"
	"yinxiang/server-go/internal/provider"
	"yinxiang/server-go/internal/skill"
)

type phase2Config struct {
	ZigClient      string
	ZigArgs        string
	ZigWebURL      string
	KwsLog         string
	InstructionLog string
	SwitchKeywords string
	NoZigLaunch    bool
	ListenHost     string
	AdvertiseHost  string
	SelfTest       bool
	ConnectWait    time.Duration
}

type observedRPC struct {
	ID      string
	Command string
	Payload string
}

type e2eNode struct {
	name      string
	wsPort    int
	musicPort int
	wsURL     string
	baseHTTP  string
	tmpDir    string
	memStore  *memory.Store
	musicSk   *skill.MusicSkill
	srv       *gateway.Server
	sess      *device.Session
	cancel    context.CancelFunc
	serveDone chan struct{}

	mu       sync.Mutex
	reqs     []observedRPC
	resps    map[string][]gateway.Response
	reqOrder []string
	notify   chan struct{}
}

func startE2ENode(parent context.Context, name, model, listenHost, advHost string, enableMusic bool) (*e2eNode, error) {
	if listenHost == "" {
		listenHost = "127.0.0.1"
	}
	if advHost == "" {
		advHost = listenHost
		if advHost == "0.0.0.0" {
			advHost = "127.0.0.1"
		}
	}

	tmpDir, err := os.MkdirTemp("", "yinxiang-e2e-"+name+"-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	wsPort := freePortOn(listenHost)
	musicPort := 0
	musicDir := filepath.Join(tmpDir, "music")
	if enableMusic {
		musicPort = freePortOn(listenHost)
		if err := os.MkdirAll(musicDir, 0o755); err != nil {
			cleanup()
			return nil, err
		}
		if err := writeTinyWAV(filepath.Join(musicDir, "晴天.wav"), 16000, 16000*2); err != nil {
			cleanup()
			return nil, err
		}
	}

	cfg := gateway.DefaultConfig()
	cfg.Server.Host = listenHost
	cfg.Server.Port = wsPort
	cfg.Auth.Users = []gateway.AuthUser{{Username: "e2e", Password: "secret"}}
	cfg.LLM = gateway.LLMConfig{Provider: "echo", Model: model}
	cfg.Memory = gateway.MemoryConfig{
		Enabled:          true,
		DBPath:           filepath.Join(tmpDir, "mem.db"),
		FactsMaxInPrompt: 10,
	}
	cfg.Admin.Enabled = true
	cfg.Greeting = ""
	cfg.ReplyPrefix = ""
	cfg.ErrorMessage = "出错了"
	cfg.CallAIKeywords = []string{"请", "你"}
	cfg.Interrupt = gateway.InterruptConfig{
		Keywords:     []string{"闭嘴", "停止"},
		MatchMode:    "prefix",
		KwsInterrupt: true,
	}
	cfg.Music.Enabled = enableMusic
	if enableMusic {
		cfg.Music.Dirs = []string{musicDir}
		cfg.Music.HTTP.Port = musicPort
		cfg.Music.HTTP.BaseURL = fmt.Sprintf("http://%s:%d", advHost, musicPort)
		cfg.Music.Search.IndexFile = filepath.Join(tmpDir, "idx.json")
		zeroFloat := 0.0
		cfg.Music.Search.DirWatchIntervalSec = &zeroFloat
		cfg.Music.History.File = filepath.Join(tmpDir, "story.json")
		cfg.Music.History.MusicFile = filepath.Join(tmpDir, "music_hist.json")
		cfg.Music.History.FavoritesFile = filepath.Join(tmpDir, "fav.json")
		cfg.Music.History.StateDB = filepath.Join(tmpDir, "music_state.db")
		falseBool := false
		cfg.Music.Commands.AbortXiaoAIOnPlay = &falseBool
		zeroInt := 0
		cfg.Music.Player.StatusPollSec = &zeroInt
	}
	cfg.Music.ApplyDefaults()

	memStore, err := memory.Open(cfg.Memory.DBPath)
	if err != nil {
		cleanup()
		return nil, err
	}

	echo := provider.NewEchoProvider(provider.EchoConfig{
		Model:      model,
		ChunkSize:  4,
		ChunkDelay: 5 * time.Millisecond,
	})
	cfgMgr := gateway.NewConfigManager("", cfg)
	chatSk := skill.NewChatSkill(cfg, echo, echo.Model())
	chatSk.SetMemory(memStore)
	weatherSk := skill.NewWeatherSkill(cfg.Weather, "", nil)
	musicSk := skill.NewMusicSkill(cfg.Music, nil)
	router := skill.NewRouter(musicSk, weatherSk, chatSk)

	srv := gateway.NewServer(cfgMgr, gateway.ServerCallbacks{
		OnConnect: func(_ context.Context, _ *http.Request, host string, _ bool) {
			if enableMusic && host != "" {
				musicSk.SetBaseURLForConnection(host)
			}
		},
		OnDisconnect: func(active bool) {
			if active {
				router.StopAll()
			}
		},
	})
	sess := device.NewSession(srv.Manager())
	sess.Attach()
	router.Attach(sess)

	adm := admin.NewServer(admin.Dependencies{
		ConfigManager: cfgMgr,
		Memory:        memStore,
		Session:       sess,
		ConnectedFunc: srv.Manager().HasConnection,
		ProviderFunc: func() admin.ProviderInfo {
			return admin.ProviderInfo{Name: echo.Name(), Model: echo.Model(), Endpoint: echo.Endpoint()}
		},
		SkillsFunc: router.Names,
		MusicFunc:  musicSk.Status,
	})
	srv.Mount("/admin", adm, true)
	srv.Mount("/admin/", adm, true)

	nodeCtx, cancel := context.WithCancel(parent)
	n := &e2eNode{
		name:      name,
		wsPort:    wsPort,
		musicPort: musicPort,
		wsURL:     fmt.Sprintf("ws://%s:%d/?u=e2e&p=secret", advHost, wsPort),
		baseHTTP:  fmt.Sprintf("http://%s:%d", advHost, wsPort),
		tmpDir:    tmpDir,
		memStore:  memStore,
		musicSk:   musicSk,
		srv:       srv,
		sess:      sess,
		cancel:    cancel,
		serveDone: make(chan struct{}),
		resps:     make(map[string][]gateway.Response),
		notify:    make(chan struct{}, 128),
	}

	srv.RPC().SetRequestObserver(func(req gateway.Request) {
		payload := ""
		if req.Payload != nil {
			payload = string(*req.Payload)
		}
		n.mu.Lock()
		n.reqs = append(n.reqs, observedRPC{ID: req.ID, Command: req.Command, Payload: payload})
		n.reqOrder = append(n.reqOrder, req.ID)
		n.mu.Unlock()
		select {
		case n.notify <- struct{}{}:
		default:
		}
	})
	srv.RPC().SetResponseObserver(func(resp gateway.Response) {
		n.mu.Lock()
		n.resps[resp.ID] = append(n.resps[resp.ID], resp)
		n.mu.Unlock()
		select {
		case n.notify <- struct{}{}:
		default:
		}
	})

	if enableMusic {
		if err := musicSk.Start(nodeCtx); err != nil {
			cancel()
			_ = memStore.Close()
			cleanup()
			return nil, err
		}
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", listenHost, wsPort))
	if err != nil {
		_ = musicSk.Shutdown()
		cancel()
		_ = memStore.Close()
		cleanup()
		return nil, err
	}
	go func() {
		defer close(n.serveDone)
		_ = srv.Serve(nodeCtx, ln)
	}()

	return n, nil
}

func (n *e2eNode) shutdown() {
	n.cancel()
	<-n.serveDone
	_ = n.musicSk.Shutdown()
	_ = n.memStore.Close()
	_ = os.RemoveAll(n.tmpDir)
}

func (n *e2eNode) clearObserved() {
	n.mu.Lock()
	n.reqs = nil
	n.resps = make(map[string][]gateway.Response)
	n.reqOrder = nil
	n.mu.Unlock()
}

func (n *e2eNode) observedSnapshot() ([]observedRPC, map[string][]gateway.Response) {
	n.mu.Lock()
	defer n.mu.Unlock()
	reqs := append([]observedRPC(nil), n.reqs...)
	resps := make(map[string][]gateway.Response, len(n.resps))
	for k, v := range n.resps {
		resps[k] = append([]gateway.Response(nil), v...)
	}
	return reqs, resps
}

func (n *e2eNode) waitFor(d time.Duration, pred func() bool) bool {
	dl := time.Now().Add(d)
	for time.Now().Before(dl) {
		if pred() {
			return true
		}
		select {
		case <-n.notify:
		case <-time.After(30 * time.Millisecond):
		}
	}
	return pred()
}

// safeLogFile manages baseline seeding and clean restoration of device monitor log files.
type safeLogFile struct {
	path    string
	existed bool
	orig    []byte
	dirNew  bool
}

func prepareLogFile(path, baseline string) (*safeLogFile, error) {
	dir := filepath.Dir(path)
	dirNew := false
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		dirNew = true
	}
	sf := &safeLogFile{path: path, dirNew: dirNew}
	if b, err := os.ReadFile(path); err == nil {
		sf.existed = true
		sf.orig = b
	}
	if err := os.WriteFile(path, []byte(baseline), 0o644); err != nil {
		return nil, err
	}
	return sf, nil
}

func (sf *safeLogFile) appendLine(line string) error {
	f, err := os.OpenFile(sf.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if !strings.HasSuffix(line, "\n") {
		line += "\n"
	}
	_, err = f.WriteString(line)
	return err
}

func (sf *safeLogFile) restore() {
	if sf == nil {
		return
	}
	if sf.existed {
		_ = os.WriteFile(sf.path, sf.orig, 0o644)
	} else {
		_ = os.Remove(sf.path)
	}
	if sf.dirNew {
		_ = os.Remove(filepath.Dir(sf.path))
	}
}

func formatInstructionLine(namespace, name string, isFinal bool, text, speakerID string) string {
	payload := map[string]any{
		"is_final": isFinal,
		"results":  []map[string]string{{"text": text}},
	}
	if speakerID != "" {
		payload["speaker_id"] = speakerID
	}
	obj := map[string]any{
		"header":  map[string]string{"namespace": namespace, "name": name},
		"payload": payload,
	}
	b, _ := json.Marshal(obj)
	return string(b)
}

func synthPCM24k(samples int, freqHz float64) []byte {
	out := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		v := int16(math.Sin(2*math.Pi*freqHz*float64(i)/24000.0) * 8000.0)
		out[i*2] = byte(uint16(v))
		out[i*2+1] = byte(uint16(v) >> 8)
	}
	return out
}

func runPhase2(ctx context.Context, cfg phase2Config) []stepResult {
	var out []stepResult
	add := func(name, status, detail string) {
		out = append(out, stepResult{Name: name, Status: status, Detail: detail})
	}

	tag := "真Zig客户端"
	if cfg.SelfTest {
		tag = "SELFTEST模拟对端"
	}

	if !cfg.SelfTest && !cfg.NoZigLaunch && strings.TrimSpace(cfg.ZigClient) == "" {
		add("P2-1 instruction 监视器上行真回环", "PENDING", "未指定 -zig-client（等待 Charlie 集成产物后使用 -phase2 -zig-client <path> 补跑）")
		add("P2-2 TTS 下行 PCM play Stream 到音箱播放路径", "PENDING", "未指定 -zig-client；服务端 device.Session.StartPlay/SendPlayStream/StopPlay 已在 phase2_test 骨架校验")
		add("P2-3 music start_play RPC 与 player_play_url 真链路", "PENDING", "未指定 -zig-client；MusicSkill 仍走 run_shell player_play_url，start_play 线上契约将在真客户端联调时双验")
		add("P2-4 -switch 多服务端语音切换", "PENDING", "未指定 -zig-client（待真客户端接入双 server-go A/B 切换验证）")
		return out
	}

	nodeA, err := startE2ENode(ctx, "a", "echo-srv-a", cfg.ListenHost, cfg.AdvertiseHost, true)
	if err != nil {
		add("P2 环境初始化（Server A）", "FAIL", err.Error())
		return out
	}
	defer nodeA.shutdown()

	nodeB, err := startE2ENode(ctx, "b", "echo-srv-b", cfg.ListenHost, cfg.AdvertiseHost, false)
	if err != nil {
		add("P2 环境初始化（Server B）", "FAIL", err.Error())
		return out
	}
	defer nodeB.shutdown()

	kwsPath := cfg.KwsLog
	instrPath := cfg.InstructionLog
	var clientTmp string
	if cfg.SelfTest {
		clientTmp, err = os.MkdirTemp("", "yinxiang-p2-selftest-*")
		if err != nil {
			add("P2 环境初始化（selftest tmp）", "FAIL", err.Error())
			return out
		}
		defer os.RemoveAll(clientTmp)
		kwsPath = filepath.Join(clientTmp, "kws.log")
		instrPath = filepath.Join(clientTmp, "instruction.log")
	} else {
		if kwsPath == "" {
			kwsPath = "/tmp/open-xiaoai/kws.log"
		}
		if instrPath == "" {
			instrPath = "/tmp/mico_aivs_lab/instruction.log"
		}
	}

	kwsFile, err := prepareLogFile(kwsPath, "__STARTED__\n")
	if err != nil {
		add("P2 环境初始化（kws.log）", "FAIL", err.Error())
		return out
	}
	defer kwsFile.restore()

	noiseLine := formatInstructionLine("TTS", "Speak", true, "启动基线噪声", "")
	instrFile, err := prepareLogFile(instrPath, noiseLine+"\n")
	if err != nil {
		add("P2 环境初始化（instruction.log）", "FAIL", err.Error())
		return out
	}
	defer instrFile.restore()

	kw1, kw2 := splitSwitchKeywords(cfg.SwitchKeywords)

	var clientLogs lockedBuffer
	var sim *simPhase2Client
	if cfg.SelfTest {
		sim = startSimPhase2Client(ctx, []string{nodeA.wsURL, nodeB.wsURL}, kwsPath, instrPath, kw1, kw2)
		defer sim.stop()
	} else if !cfg.NoZigLaunch {
		repoRoot, zigBin := resolveRepoRootAndClient(cfg.ZigClient)
		cfgFile := filepath.Join(nodeA.tmpDir, "config.ini")
		webPort := freePortOn("127.0.0.1")
		if cfg.ZigWebURL == "" {
			cfg.ZigWebURL = fmt.Sprintf("http://127.0.0.1:%d", webPort)
		}
		iniContent := fmt.Sprintf(`[audio]
alsa_device = noop
playback_gain = 1.00

[open_xiaoai]
servers = %s,%s
switch = on
switch_keywords = %s,%s

[web]
enabled = on
port = %d
`, nodeA.wsURL, nodeB.wsURL, kw1, kw2, webPort)
		if err := os.WriteFile(cfgFile, []byte(iniContent), 0o600); err != nil {
			add("P2 环境初始化（config.ini）", "FAIL", err.Error())
			return out
		}
		rawArgs := cfg.ZigArgs
		hasConfigOrURL := strings.Contains(rawArgs, "{config}") || strings.Contains(rawArgs, "{url1}")
		args := expandZigArgs(rawArgs, map[string]string{
			"{url1}":            nodeA.wsURL,
			"{url2}":            nodeB.wsURL,
			"{config}":          cfgFile,
			"{web_port}":        fmt.Sprintf("%d", webPort),
			"{kws_log}":         kwsPath,
			"{instruction_log}": instrPath,
			"{tmp_dir}":         nodeA.tmpDir,
		})
		if !hasConfigOrURL {
			args = append(args, "-c", cfgFile)
		}
		cmd := exec.CommandContext(ctx, zigBin, args...)
		cmd.Dir = repoRoot
		cmd.Stdout = &clientLogs
		cmd.Stderr = &clientLogs
		if err := cmd.Start(); err != nil {
			add("P2 启动真 Zig 客户端", "FAIL", err.Error())
			return out
		}
		defer func() {
			_ = cmd.Process.Signal(os.Interrupt)
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
			for _, r := range out {
				if r.Status == "FAIL" {
					fmt.Printf("\n--- Zig Client Logs ---\n%s\n", clientLogs.String())
					break
				}
			}
		}()
	} else {
		fmt.Printf("P2 waiting for external Zig client:\n  serverA=%s\n  serverB=%s\n  kws_log=%s\n  instruction_log=%s\n",
			nodeA.wsURL, nodeB.wsURL, kwsPath, instrPath)
	}

	waitConnect := cfg.ConnectWait
	if waitConnect <= 0 {
		waitConnect = 20 * time.Second
	}
	if !nodeA.waitFor(waitConnect, nodeA.srv.Manager().HasConnection) {
		add("P2 连接 Server A（"+tag+"）", "FAIL", fmt.Sprintf("等待 %s 超时未连接 (%s)；clientLog=%s", waitConnect, nodeA.wsURL, trimLog(clientLogs.String())))
		return out
	}
	// Give FileTail monitors at least one poll cycle to establish EOF baseline.
	time.Sleep(350 * time.Millisecond)

	// ------------------------------------------------------------------
	// P2-1: instruction 监视器上行真回环 + non-final/TTS 过滤 + kws 去重 stop_tts
	// ------------------------------------------------------------------
	nodeA.clearObserved()
	_ = instrFile.appendLine(formatInstructionLine("SpeechRecognizer", "RecognizeResult", false, "非最终过滤校验", "e2e-drop"))
	_ = instrFile.appendLine(formatInstructionLine("TTS", "Speak", true, "非识别命名空间校验", "e2e-drop"))
	time.Sleep(450 * time.Millisecond)

	_, dropBody := httpStatus(nodeA.baseHTTP+"/admin/api/messages?speaker_id=e2e-drop", "e2e", "secret")
	filterOK := strings.Contains(dropBody, `"total":0`)

	_ = instrFile.appendLine(formatInstructionLine("SpeechRecognizer", "RecognizeResult", true, "请验证指令回环", "e2e-zig"))
	gotEchoMsg := nodeA.waitFor(8*time.Second, func() bool {
		_, body := httpStatus(nodeA.baseHTTP+"/admin/api/messages?speaker_id=e2e-zig", "e2e", "secret")
		return strings.Contains(body, `"provider":"echo"`) && strings.Contains(body, "请验证指令回环") && strings.Contains(body, "回声模式")
	})
	reqs1, resps1 := nodeA.observedSnapshot()
	ttsShellCount := 0
	for _, r := range reqs1 {
		if r.Command == "run_shell" && strings.Contains(r.Payload, "tts_play.sh") {
			ttsShellCount++
		}
	}

	// kws.log wake + same-timestamp dedup -> stop_tts RPC
	// Also launch an active tts-class shell task so stop_tts exercises killTts() + STOP_TTS_SYSTEM_SCRIPT
	// and catches duplicate stop_tts Responses (ox_rpc.zig:133 regression check).
	kwsBase := len(reqs1)
	var ttsTaskWG sync.WaitGroup
	var ttsTaskMu sync.Mutex
	var ttsTaskRes *device.CommandResult
	var ttsTaskErr error
	ttsTaskWG.Add(1)
	go func() {
		defer ttsTaskWG.Done()
		res, err := nodeA.sess.RunShell("sleep 5 # tts_play.sh", 6000)
		ttsTaskMu.Lock()
		ttsTaskRes = res
		ttsTaskErr = err
		ttsTaskMu.Unlock()
	}()
	if !cfg.SelfTest {
		time.Sleep(180 * time.Millisecond)
	} else {
		time.Sleep(30 * time.Millisecond)
	}
	ts := time.Now().UnixMilli()
	_ = kwsFile.appendLine(fmt.Sprintf("%d@小爱同学", ts))
	_ = kwsFile.appendLine(fmt.Sprintf("%d@小爱同学", ts)) // duplicate ts must be deduped by KwsLogMonitor
	gotStopTTS := nodeA.waitFor(4*time.Second, func() bool {
		reqs, resps := nodeA.observedSnapshot()
		for _, r := range reqs[kwsBase:] {
			if r.Command == "stop_tts" && len(resps[r.ID]) >= 1 {
				return true
			}
		}
		return false
	})
	// Allow window to detect duplicate stop_tts Responses (e.g. STOP_TTS_SYSTEM_SCRIPT reusing id).
	time.Sleep(500 * time.Millisecond)
	ttsTaskWG.Wait()
	ttsTaskMu.Lock()
	activeTTSRes := ttsTaskRes
	activeTTSErr := ttsTaskErr
	ttsTaskMu.Unlock()
	reqsAfterKws, respsAfterKws := nodeA.observedSnapshot()
	stopTTSCount := 0
	dupRespCount := 0
	stopTTSDupResp := 0
	stopTTSCode0 := false
	for _, rs := range respsAfterKws {
		if len(rs) > 1 {
			dupRespCount += len(rs) - 1
		}
	}
	for _, r := range reqsAfterKws[kwsBase:] {
		if r.Command == "stop_tts" {
			stopTTSCount++
			rs := respsAfterKws[r.ID]
			if len(rs) > 1 {
				stopTTSDupResp += len(rs) - 1
			}
			if len(rs) >= 1 && rs[0].Code != nil && *rs[0].Code == 0 {
				stopTTSCode0 = true
			}
		}
	}
	_ = resps1

	ttsKillNote := ""
	if !cfg.SelfTest {
		if activeTTSErr == nil && activeTTSRes != nil {
			ttsKillNote = fmt.Sprintf("；活跃tts_play任务exit_code=%d", activeTTSRes.ExitCode)
		} else {
			ttsKillNote = fmt.Sprintf("；活跃tts_play任务err=%v", activeTTSErr)
		}
	}

	if filterOK && gotEchoMsg && ttsShellCount >= 1 && gotStopTTS && stopTTSCode0 && stopTTSCount == 1 {
		detail := fmt.Sprintf("过滤非final/TTS=ok；instruction上行→echo流式(%d句tts_play.sh)→SQLite落库；kws去重后stop_tts=%d次(code=0)%s", ttsShellCount, stopTTSCount, ttsKillNote)
		if dupRespCount > 0 || stopTTSDupResp > 0 {
			detail += fmt.Sprintf("；WARNING: 收到重复 Response(total=%d, stop_tts=%d)", dupRespCount, stopTTSDupResp)
		} else {
			detail += "；零重复Response"
		}
		add("P2-1 instruction 监视器上行真回环（"+tag+"）", "PASS", detail)
	} else {
		add("P2-1 instruction 监视器上行真回环（"+tag+"）", "FAIL",
			fmt.Sprintf("filterOK=%v gotEchoMsg=%v ttsShell=%d gotStopTTS=%v stopTTSCount=%d stopTTSCode0=%v dupResp=%d totalDup=%d%s",
				filterOK, gotEchoMsg, ttsShellCount, gotStopTTS, stopTTSCount, stopTTSCode0, stopTTSDupResp, dupRespCount, ttsKillNote))
	}

	// ------------------------------------------------------------------
	// P2-2: TTS 下行 PCM play Stream 到音箱播放路径（device.Session 真链路）
	// ------------------------------------------------------------------
	beforePlayFrames := readZigPlayFrames(cfg.ZigWebURL, sim)
	playErrStart := nodeA.sess.StartPlay(device.AudioConfig{
		PCM: "noop", Channels: 1, BitsPerSample: 16, SampleRate: 24000, PeriodSize: 320, BufferSize: 1280,
	})
	pcmChunk := synthPCM24k(1280, 440.0)
	var playSendErr error
	for i := 0; i < 3; i++ {
		if err := nodeA.sess.SendPlayStream(pcmChunk); err != nil {
			playSendErr = err
			break
		}
	}
	gotPlayFrames := nodeA.waitFor(4*time.Second, func() bool {
		after := readZigPlayFrames(cfg.ZigWebURL, sim)
		if after >= 0 && beforePlayFrames >= 0 {
			return after-beforePlayFrames >= 3
		}
		return false
	})
	playErrStop := nodeA.sess.StopPlay()
	afterPlayFrames := readZigPlayFrames(cfg.ZigWebURL, sim)

	if playErrStart == nil && playSendErr == nil && playErrStop == nil && gotPlayFrames {
		add("P2-2 TTS 下行 PCM play Stream 到音箱播放路径（"+tag+"）", "PASS",
			fmt.Sprintf("device.Session StartPlay(24k)→3×%dB 裸格式 play Stream→StopPlay 全通，对端实收帧增量=%d（注：cmd/server ChatSkill 默认仍走 tts_play.sh）",
				len(pcmChunk), afterPlayFrames-beforePlayFrames))
	} else if playErrStart == nil && playSendErr == nil && playErrStop == nil && afterPlayFrames < 0 {
		add("P2-2 TTS 下行 PCM play Stream 到音箱播放路径（"+tag+"）", "PENDING",
			fmt.Sprintf("StartPlay/3×SendPlayStream/StopPlay RPC 已成功返回，但未获取到对端 ox_play_frames 计数（请传 -zig-web-url）"))
	} else {
		add("P2-2 TTS 下行 PCM play Stream 到音箱播放路径（"+tag+"）", "FAIL",
			fmt.Sprintf("startErr=%v sendErr=%v stopErr=%v before=%d after=%d",
				playErrStart, playSendErr, playErrStop, beforePlayFrames, afterPlayFrames))
	}

	// ------------------------------------------------------------------
	// P2-3: music start_play RPC 与 player_play_url 真链路
	// ------------------------------------------------------------------
	nodeA.waitFor(3*time.Second, func() bool {
		code, body := httpStatus(nodeA.baseHTTP+"/admin/api/music/status", "e2e", "secret")
		return code == http.StatusOK && strings.Contains(body, `"indexed_count":1`)
	})
	nodeA.clearObserved()
	// Wave 20: natural-language "播放晴天" bypasses Layer-0 reflex and executes via Eino MusicPlugin (ExecuteText);
	// exact reflex commands like "暂停" continue flowing over instruction.log -> MusicSkill.OnEvent.
	_, _ = nodeA.musicSk.ExecuteText("播放晴天")
	var playURL string
	gotMusicURL := nodeA.waitFor(6*time.Second, func() bool {
		reqs, _ := nodeA.observedSnapshot()
		for _, r := range reqs {
			if r.Command == "run_shell" && strings.Contains(r.Payload, "player_play_url") {
				var script string
				if err := json.Unmarshal([]byte(r.Payload), &script); err == nil {
					if m := urlExtractRe.FindString(script); m != "" {
						playURL = m
						return true
					}
				}
			}
		}
		return false
	})
	wavOK := false
	if playURL != "" {
		if resp, err := http.Get(playURL); err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			wavOK = resp.StatusCode == http.StatusOK && len(b) == 44+16000*2 && bytes.HasPrefix(b, []byte("RIFF"))
		}
	}
	// Check whether client answered the player_play_url run_shell RPC cleanly.
	musicRespOK := nodeA.waitFor(3*time.Second, func() bool {
		reqsM, respsM := nodeA.observedSnapshot()
		for _, r := range reqsM {
			if r.Command == "run_shell" && strings.Contains(r.Payload, "player_play_url") {
				if rs := respsM[r.ID]; len(rs) > 0 && rs[0].Data != nil {
					return true
				}
			}
		}
		return false
	})
	// Also verify start_play/stop_play RPC contract for music PCM path (note MusicSkill itself uses player_play_url).
	mStartErr := nodeA.sess.StartPlay(device.AudioConfig{PCM: "noop", Channels: 1, BitsPerSample: 16, SampleRate: 24000})
	mStopErr := nodeA.sess.StopPlay()
	// Verify music pause control command.
	_ = instrFile.appendLine(formatInstructionLine("SpeechRecognizer", "RecognizeResult", true, "暂停", "e2e-zig"))
	gotPause := nodeA.waitFor(4*time.Second, func() bool {
		reqs, _ := nodeA.observedSnapshot()
		for _, r := range reqs {
			if r.Command == "run_shell" && strings.Contains(r.Payload, "mphelper pause") {
				return true
			}
		}
		return false
	})

	// Also verify run_shell JSON payload unescaping (protects player_play_url '{"url":"...","type":1}').
	unescapeNote := ""
	unescapeOK := true
	if !cfg.SelfTest {
		wantJSON := `{"url":"http://127.0.0.1/ok","type":1}`
		uRes, uErr := nodeA.sess.RunShell(`printf '%s' '`+wantJSON+`'`, 3000)
		if uErr != nil || uRes == nil || uRes.Stdout != wantJSON {
			unescapeOK = false
			got := ""
			if uRes != nil {
				got = uRes.Stdout
			}
			unescapeNote = fmt.Sprintf("；WARNING: run_shell payload 反转义失败(err=%v got=%q want=%q)", uErr, got, wantJSON)
		} else {
			unescapeNote = "；payload反转义=ok"
		}
	}

	if gotMusicURL && wavOK && musicRespOK && mStartErr == nil && mStopErr == nil && gotPause {
		detail := "播放晴天→run_shell(player_play_url)→HTTP 200 完整WAV(32044B)；暂停→mphelper pause；start_play/stop_play 契约 code=0（注：MusicSkill 本体走 player_play_url）" + unescapeNote
		if !unescapeOK {
			add("P2-3 music start_play RPC 与 player_play_url 真链路（"+tag+"）", "FAIL", detail)
		} else {
			add("P2-3 music start_play RPC 与 player_play_url 真链路（"+tag+"）", "PASS", detail)
		}
	} else {
		add("P2-3 music start_play RPC 与 player_play_url 真链路（"+tag+"）", "FAIL",
			fmt.Sprintf("gotMusicURL=%v wavOK=%v musicRespOK=%v startErr=%v stopErr=%v gotPause=%v url=%q%s",
				gotMusicURL, wavOK, musicRespOK, mStartErr, mStopErr, gotPause, playURL, unescapeNote))
	}

	// ------------------------------------------------------------------
	// P2-4: -switch 多服务端语音切换（Server A <-> Server B）
	// ------------------------------------------------------------------
	_ = instrFile.appendLine(formatInstructionLine("SpeechRecognizer", "RecognizeResult", true, "帮我切换到"+kw1, "e2e-switch-leak"))
	switchedToB := nodeB.waitFor(8*time.Second, func() bool {
		return nodeB.srv.Manager().HasConnection() && !nodeA.srv.Manager().HasConnection()
	})
	_, leakBody := httpStatus(nodeA.baseHTTP+"/admin/api/messages?speaker_id=e2e-switch-leak", "e2e", "secret")
	noLeak := strings.Contains(leakBody, `"total":0`)

	gotEchoOnB := false
	noBleedToA := false
	if switchedToB {
		time.Sleep(250 * time.Millisecond)
		_ = instrFile.appendLine(formatInstructionLine("SpeechRecognizer", "RecognizeResult", true, "请第二台回声验证", "e2e-zig-b"))
		gotEchoOnB = nodeB.waitFor(8*time.Second, func() bool {
			_, body := httpStatus(nodeB.baseHTTP+"/admin/api/messages?speaker_id=e2e-zig-b", "e2e", "secret")
			return strings.Contains(body, `"provider":"echo"`) && strings.Contains(body, "请第二台回声验证")
		})
		_, bleedBody := httpStatus(nodeA.baseHTTP+"/admin/api/messages?speaker_id=e2e-zig-b", "e2e", "secret")
		noBleedToA = strings.Contains(bleedBody, `"total":0`)
	}

	switchedBackToA := false
	if nodeB.srv.Manager().HasConnection() && !nodeA.srv.Manager().HasConnection() {
		_ = instrFile.appendLine(formatInstructionLine("SpeechRecognizer", "RecognizeResult", true, "进入"+kw2, "e2e-switch-leak2"))
		switchedBackToA = nodeA.waitFor(8*time.Second, func() bool {
			return nodeA.srv.Manager().HasConnection() && !nodeB.srv.Manager().HasConnection()
		})
	}

	if switchedToB && noLeak && gotEchoOnB && noBleedToA && switchedBackToA {
		add("P2-4 -switch 多服务端语音切换（"+tag+"）", "PASS",
			fmt.Sprintf("A→(%s)→B 成功且切换词未泄露给 A；B 独立完成 echo 对话落库；B→(%s)→A 回切成功", kw1, kw2))
	} else {
		add("P2-4 -switch 多服务端语音切换（"+tag+"）", "FAIL",
			fmt.Sprintf("switchedToB=%v noLeak=%v gotEchoOnB=%v noBleedToA=%v switchedBackToA=%v",
				switchedToB, noLeak, gotEchoOnB, noBleedToA, switchedBackToA))
	}

	return out
}

func readZigPlayFrames(webURL string, sim *simPhase2Client) int64 {
	if sim != nil {
		sim.mu.Lock()
		defer sim.mu.Unlock()
		return sim.playFrames
	}
	if strings.TrimSpace(webURL) == "" {
		return -1
	}
	code, body := httpStatus(strings.TrimRight(webURL, "/")+"/api/status", "", "")
	if code != http.StatusOK {
		return -1
	}
	var st struct {
		OxPlayFrames int64 `json:"ox_play_frames"`
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		return -1
	}
	return st.OxPlayFrames
}

func splitSwitchKeywords(csv string) (string, string) {
	parts := strings.Split(csv, ",")
	var clean []string
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return "小智模式", "对话模式"
	}
	if len(clean) == 1 {
		return clean[0], clean[0]
	}
	return clean[0], clean[1]
}

func expandZigArgs(tmpl string, repl map[string]string) []string {
	if strings.TrimSpace(tmpl) == "" {
		return nil
	}
	for k, v := range repl {
		tmpl = strings.ReplaceAll(tmpl, k, v)
	}
	return strings.Fields(tmpl)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func resolveRepoRootAndClient(zigClient string) (repoRoot, resolvedClient string) {
	cwd, _ := os.Getwd()
	repoRoot = cwd
	if _, err := os.Stat(filepath.Join(cwd, "go.mod")); err == nil {
		repoRoot = filepath.Dir(cwd)
	}
	if filepath.IsAbs(zigClient) {
		return repoRoot, zigClient
	}
	if _, err := os.Stat(zigClient); err == nil {
		abs, _ := filepath.Abs(zigClient)
		return repoRoot, abs
	}
	cand := filepath.Join(repoRoot, zigClient)
	if _, err := os.Stat(cand); err == nil {
		return repoRoot, cand
	}
	return repoRoot, zigClient
}

func freePortOn(host string) int {
	if host == "" {
		host = "127.0.0.1"
	}
	l, err := net.Listen("tcp", host+":0")
	if err != nil {
		fatalf("listen free port on %s: %v", host, err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// ---------------------------------------------------------------------------
// Built-in simulated peer solely to exercise and race-test Phase 2 assertions.
// ---------------------------------------------------------------------------

type simPhase2Client struct {
	urls      []string
	kwsLog    string
	instrLog  string
	kw1, kw2  string
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	mu        sync.Mutex
	playFrames int64
}

func startSimPhase2Client(parent context.Context, urls []string, kwsLog, instrLog, kw1, kw2 string) *simPhase2Client {
	ctx, cancel := context.WithCancel(parent)
	s := &simPhase2Client{
		urls:     urls,
		kwsLog:   kwsLog,
		instrLog: instrLog,
		kw1:      kw1,
		kw2:      kw2,
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	go s.run()
	return s
}

func (s *simPhase2Client) stop() {
	s.cancel()
	<-s.done
}

func (s *simPhase2Client) run() {
	defer close(s.done)
	idx := 0
	kwsOff := fileLen(s.kwsLog)
	instrOff := fileLen(s.instrLog)
	lastTs := ""

	for s.ctx.Err() == nil {
		url := s.urls[idx%len(s.urls)]
		conn, _, err := websocket.Dial(s.ctx, url, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Basic " + basicAuth("e2e", "secret")}},
		})
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}

		readErr := make(chan error, 1)
		connCtx, connCancel := context.WithCancel(s.ctx)
		go func() {
			for {
				mt, data, err := conn.Read(connCtx)
				if err != nil {
					readErr <- err
					return
				}
				if mt == websocket.MessageBinary {
					if st, err := gateway.ParseStreamMessage(data); err == nil && st.Tag == "play" && len(st.Bytes) > 0 {
						s.mu.Lock()
						s.playFrames++
						s.mu.Unlock()
					}
					continue
				}
				msg, err := gateway.ParseTextMessage(data)
				if err != nil || msg.Request == nil {
					continue
				}
				req := *msg.Request
				var resp gateway.Response
				if req.Command == "run_shell" {
					raw := json.RawMessage(`{"stdout":"","stderr":"","exit_code":0}`)
					resp = gateway.Response{ID: req.ID, Data: &raw}
				} else {
					resp = gateway.SuccessResponse()
					resp.ID = req.ID
				}
				if b, err := gateway.MarshalResponse(resp); err == nil {
					_ = conn.Write(connCtx, websocket.MessageText, b)
				}
			}
		}()

		ticker := time.NewTicker(40 * time.Millisecond)
		switched := false
		for !switched && connCtx.Err() == nil {
			select {
			case <-readErr:
				switched = true
			case <-ticker.C:
				var lines []string
				lines, kwsOff = readNewLines(s.kwsLog, kwsOff)
				for _, ln := range lines {
					ln = strings.TrimSpace(ln)
					if ln == "" || ln == "__STARTED__" {
						continue
					}
					at := strings.IndexByte(ln, '@')
					if at <= 0 {
						continue
					}
					ts := ln[:at]
					if ts == lastTs {
						continue
					}
					lastTs = ts
					if b, err := gateway.EncodeEvent("kws", map[string]string{"Type": "Keyword", "Keyword": ln[at+1:]}); err == nil {
						_ = conn.Write(connCtx, websocket.MessageText, b)
					}
				}

				lines, instrOff = readNewLines(s.instrLog, instrOff)
				for _, ln := range lines {
					ln = strings.TrimSpace(ln)
					if !strings.Contains(strings.ToLower(ln), "speechrecognizer") ||
						!strings.Contains(ln, "RecognizeResult") ||
						!strings.Contains(ln, `"is_final":true`) {
						continue
					}
					if strings.Contains(ln, s.kw1) || strings.Contains(ln, s.kw2) {
						idx++
						switched = true
						break
					}
					if b, err := gateway.EncodeEvent("instruction", map[string]string{"NewLine": ln}); err == nil {
						_ = conn.Write(connCtx, websocket.MessageText, b)
					}
				}
			}
		}
		ticker.Stop()
		connCancel()
		_ = conn.Close(websocket.StatusNormalClosure, "switch")
	}
}

func fileLen(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func readNewLines(path string, offset int64) ([]string, int64) {
	b, err := os.ReadFile(path)
	if err != nil || int64(len(b)) <= offset {
		return nil, offset
	}
	chunk := string(b[offset:])
	lastNL := strings.LastIndexByte(chunk, '\n')
	if lastNL < 0 {
		return nil, offset
	}
	return strings.Split(chunk[:lastNL], "\n"), offset + int64(lastNL) + 1
}
