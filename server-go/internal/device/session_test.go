package device

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"yinxiang/server-go/internal/gateway"
)

func TestSessionRPCProxies(t *testing.T) {
	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := NewSession(mgr)

	var lastCmd string
	var lastPayload string
	rpc.Init(func(req gateway.Request) error {
		lastCmd = req.Command
		if req.Payload != nil {
			lastPayload = string(*req.Payload)
		} else {
			lastPayload = ""
		}
		switch req.Command {
		case "run_shell":
			raw := json.RawMessage(`{"stdout":"hello\n","stderr":"","exit_code":0}`)
			if req.Payload != nil && strings.Contains(string(*req.Payload), "tts_play.sh") {
				raw = json.RawMessage(`{"stdout":"/tmp/tts/tts_mock.mp3","stderr":"","exit_code":0}`)
			}
			rpc.OnResponse(gateway.Response{ID: req.ID, Data: &raw})
		default:
			resp := gateway.SuccessResponse()
			resp.ID = req.ID
			rpc.OnResponse(resp)
		}
		return nil
	})

	// run_shell
	res, err := sess.RunShell("echo hello", 1000)
	if err != nil || lastCmd != "run_shell" || res.Stdout != "hello\n" || res.ExitCode != 0 {
		t.Fatalf("RunShell unexpected: cmd=%q res=%+v err=%v", lastCmd, res, err)
	}

	// PlayTTS escapes single quotes
	if err := sess.PlayTTS("it's ok", true); err != nil {
		t.Fatalf("PlayTTS: %v", err)
	}
	var ttsScript string
	if err := json.Unmarshal([]byte(lastPayload), &ttsScript); err != nil {
		t.Fatalf("unmarshal tts script: %v (raw=%s)", err, lastPayload)
	}
	if !strings.Contains(ttsScript, `tts_play.sh 'it'\''s ok'`) {
		t.Fatalf("expected single-quote escape in %q", ttsScript)
	}

	// stop_tts
	if err := sess.StopTTS(); err != nil || lastCmd != "stop_tts" {
		t.Fatalf("StopTTS unexpected: cmd=%q err=%v", lastCmd, err)
	}

	// start_play fills defaults
	if err := sess.StartPlay(AudioConfig{SampleRate: 24000}); err != nil {
		t.Fatalf("StartPlay: %v", err)
	}
	if lastCmd != "start_play" {
		t.Fatalf("expected start_play, got %q", lastCmd)
	}
	var playCfg AudioConfig
	if err := json.Unmarshal([]byte(lastPayload), &playCfg); err != nil {
		t.Fatalf("unmarshal start_play payload: %v", err)
	}
	if playCfg.SampleRate != 24000 || playCfg.Channels != 1 || playCfg.BitsPerSample != 16 || playCfg.PCM != "noop" {
		t.Fatalf("unexpected play config defaults: %+v", playCfg)
	}

	// start_recording fills defaults
	if err := sess.StartRecording(AudioConfig{}); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	if lastCmd != "start_recording" {
		t.Fatalf("expected start_recording, got %q", lastCmd)
	}
	var recCfg AudioConfig
	if err := json.Unmarshal([]byte(lastPayload), &recCfg); err != nil {
		t.Fatalf("unmarshal start_recording payload: %v", err)
	}
	if recCfg.SampleRate != 16000 || recCfg.BufferSize != 1280 || recCfg.PeriodSize != 320 || recCfg.Backend != "noop" {
		t.Fatalf("unexpected rec config defaults: %+v", recCfg)
	}
}

func TestSessionEventAndStreamBridge(t *testing.T) {
	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := NewSession(mgr)
	sess.Attach()

	var calls []string
	sess.OnEvent(func(e gateway.Event) error {
		calls = append(calls, "l1:"+e.Event)
		return nil
	})
	sess.OnEvent(func(e gateway.Event) error {
		calls = append(calls, "l2:"+e.Event)
		return nil
	})

	playingRaw := json.RawMessage(`"Playing"`)
	if err := handlers.OnEvent(gateway.NewEvent("playing", &playingRaw)); err != nil {
		t.Fatalf("OnEvent playing: %v", err)
	}
	if sess.Status() != "playing" {
		t.Fatalf("expected playing status, got %q", sess.Status())
	}
	if strings.Join(calls, ",") != "l1:playing,l2:playing" {
		t.Fatalf("expected fan-out to both listeners, got %v", calls)
	}

	var gotPCM []byte
	sess.OnStream(func(s gateway.Stream) error {
		gotPCM = append([]byte(nil), s.Bytes...)
		return nil
	})
	want := []byte{1, 2, 3, 4}
	if err := handlers.OnStream(gateway.NewStream("record", want, nil)); err != nil {
		t.Fatalf("OnStream: %v", err)
	}
	if !bytes.Equal(gotPCM, want) {
		t.Fatalf("expected stream bytes %v, got %v", want, gotPCM)
	}
}

func TestParseInstructionTextBothFormats(t *testing.T) {
	line := `{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"results":[{"text":"你好小爱"}]}}`

	rawNewLine, _ := json.Marshal(map[string]string{"NewLine": line})
	if got := ParseInstructionText(rawNewLine); got != "你好小爱" {
		t.Fatalf("NewLine format got %q", got)
	}

	rawLegacy, _ := json.Marshal(map[string]string{"Type": "NewLine", "Line": line})
	if got := ParseInstructionText(rawLegacy); got != "你好小爱" {
		t.Fatalf("legacy Type/Line format got %q", got)
	}

	nonFinal := `{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":false,"results":[{"text":"你"}]}}`
	rawNonFinal, _ := json.Marshal(map[string]string{"NewLine": nonFinal})
	if got := ParseInstructionText(rawNonFinal); got != "" {
		t.Fatalf("expected empty for non-final result, got %q", got)
	}

	// speaker_id extracted from outer event wrapper and defaults to "default" when absent.
	rawWithSpeaker, _ := json.Marshal(map[string]string{"NewLine": line, "speaker_id": "mom", "speaker_name": "妈妈"})
	ev := ParseInstructionEvent(rawWithSpeaker)
	if ev.Text != "你好小爱" || ev.SpeakerID != "mom" || ev.SpeakerName != "妈妈" {
		t.Fatalf("unexpected ParseInstructionEvent(outer): %+v", ev)
	}

	innerSpeaker := `{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"speaker_id":"kid","results":[{"text":"讲故事"}]}}`
	rawInner, _ := json.Marshal(map[string]string{"NewLine": innerSpeaker})
	evInner := ParseInstructionEvent(rawInner)
	if evInner.Text != "讲故事" || evInner.SpeakerID != "kid" {
		t.Fatalf("unexpected ParseInstructionEvent(inner): %+v", evInner)
	}

	evDefault := ParseInstructionEvent(rawNewLine)
	if evDefault.SpeakerID != "default" || evDefault.Source != "" {
		t.Fatalf("expected default speaker_id and empty source, got %+v", evDefault)
	}

	innerASR := `{"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},"payload":{"is_final":true,"source":"asr","results":[{"text":"你好"}]}}`
	rawASR, _ := json.Marshal(map[string]string{"NewLine": innerASR})
	if evASR := ParseInstructionEvent(rawASR); evASR.Source != "asr" {
		t.Fatalf("expected source=asr, got %+v", evASR)
	}
}

func TestPlayTTSContextValidatesFirmwareOutput(t *testing.T) {
	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := NewSession(mgr)

	var nextResult json.RawMessage
	rpc.Init(func(req gateway.Request) error {
		rpc.OnResponse(gateway.Response{ID: req.ID, Data: &nextResult})
		return nil
	})

	// Empty stdout/stderr with exit_code=0 (unit test mocks) succeeds.
	nextResult = json.RawMessage(`{"stdout":"","stderr":"","exit_code":0}`)
	if err := sess.PlayTTSContext(context.Background(), "测试", 5000); err != nil {
		t.Fatalf("empty mock should succeed, got %v", err)
	}

	// Real LX06 offline bug: exit_code=0 with missing audio path MUST return error.
	nextResult = json.RawMessage(`{"stdout":"","stderr":"Failed to parse message data\nmiplayer: option requires an argument -- 'f'","exit_code":0}`)
	if err := sess.PlayTTSContext(context.Background(), "测试", 5000); err == nil {
		t.Fatal("expected error when tts_play.sh prints offline mibrain error even with exit_code=0")
	}

	// Real LX06 success: exit_code=1 (my_log not found) with /tmp/ path MUST succeed.
	nextResult = json.RawMessage(`{"stdout":"/tmp/tts/tts_abc.mp3","stderr":"line 1: my_log: not found","exit_code":1}`)
	if err := sess.PlayTTSContext(context.Background(), "测试", 5000); err != nil {
		t.Fatalf("real LX06 /tmp/ output should succeed despite exit_code=1, got %v", err)
	}
}

func TestRunShellContextMarksAISpeakingForTTSAndMiplayer(t *testing.T) {
	rpc := gateway.NewRPC()
	handlers := gateway.NewMessageHandlers(rpc)
	defer handlers.Close()
	mgr := gateway.NewMessageManager(rpc, handlers)
	sess := NewSession(mgr)

	var speakingDuringTTS, speakingDuringMiplayer, speakingDuringUbus bool
	rpc.Init(func(req gateway.Request) error {
		var script string
		if req.Payload != nil {
			_ = json.Unmarshal(*req.Payload, &script)
		}
		switch {
		case strings.Contains(script, "tts_play.sh"):
			speakingDuringTTS = sess.AISpeaking()
		case strings.Contains(script, "miplayer"):
			speakingDuringMiplayer = sess.AISpeaking()
		case strings.Contains(script, "mediaplayer"):
			speakingDuringUbus = sess.AISpeaking()
		}
		res := json.RawMessage(`{"stdout":"","stderr":"","exit_code":0}`)
		rpc.OnResponse(gateway.Response{ID: req.ID, Data: &res})
		return nil
	})

	if _, err := sess.RunShellContext(context.Background(), "/usr/sbin/tts_play.sh '你好'", 5000); err != nil {
		t.Fatalf("tts_play.sh RunShellContext: %v", err)
	}
	if !speakingDuringTTS || sess.AISpeaking() {
		t.Fatalf("expected AISpeaking true during tts_play.sh and false after (during=%v after=%v)", speakingDuringTTS, sess.AISpeaking())
	}

	if _, err := sess.RunShellContext(context.Background(), "miplayer -f 'http://127.0.0.1/a.mp3'", 5000); err != nil {
		t.Fatalf("miplayer RunShellContext: %v", err)
	}
	if !speakingDuringMiplayer || sess.AISpeaking() {
		t.Fatalf("expected AISpeaking true during miplayer and false after (during=%v after=%v)", speakingDuringMiplayer, sess.AISpeaking())
	}

	if _, err := sess.RunShellContext(context.Background(), "ubus -t 5 call mediaplayer player_play_url '{}'", 5000); err != nil {
		t.Fatalf("ubus play_url RunShellContext: %v", err)
	}
	if speakingDuringUbus || sess.AISpeaking() {
		t.Fatalf("expected AISpeaking false for non-blocking ubus play_url (during=%v after=%v)", speakingDuringUbus, sess.AISpeaking())
	}
}

func TestParseInstructionEventIsFollowUp(t *testing.T) {
	evNested := ParseInstructionEvent([]byte(`{"NewLine":"{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"speaker_id\":\"mom\",\"source\":\"asr\",\"is_follow_up\":true,\"results\":[{\"text\":\"好啊\"}]}}"}`))
	if !evNested.IsFollowUp || evNested.Text != "好啊" || evNested.SpeakerID != "mom" || evNested.Source != "asr" {
		t.Fatalf("unexpected nested follow-up event: %+v", evNested)
	}
	evPlain := ParseInstructionEvent([]byte(`{"NewLine":"{\"header\":{\"namespace\":\"SpeechRecognizer\",\"name\":\"RecognizeResult\"},\"payload\":{\"is_final\":true,\"speaker_id\":\"mom\",\"source\":\"asr\",\"results\":[{\"text\":\"你好\"}]}}"}`))
	if evPlain.IsFollowUp {
		t.Fatalf("expected IsFollowUp=false when absent, got %+v", evPlain)
	}
}
