package gateway

import "testing"

func TestDecideInstructionInterruptPrecedenceWithEmptyCallAIKeywords(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CallAIKeywords = []string{}

	dec, kw := cfg.DecideInstruction("闭嘴。")
	if dec != InstructionDecisionInterruptOnly || kw != "闭嘴" {
		t.Fatalf("expected InterruptOnly(闭嘴), got %v(%q)", dec, kw)
	}

	dec, kw = cfg.DecideInstruction("别说了")
	if dec != InstructionDecisionInterruptOnly || kw != "别说了" {
		t.Fatalf("expected InterruptOnly(别说了), got %v(%q)", dec, kw)
	}

	dec, kw = cfg.DecideInstruction("给我讲个故事")
	if dec != InstructionDecisionCallAI || kw != "*" {
		t.Fatalf("expected CallAI(*), got %v(%q)", dec, kw)
	}

	cfg.CustomReplies = []CustomReply{{Match: "测试播放文字", Text: "你好"}}
	dec, kw = cfg.DecideInstruction("测试播放文字")
	if dec != InstructionDecisionCallAI || kw != "custom_reply" {
		t.Fatalf("expected CallAI(custom_reply), got %v(%q)", dec, kw)
	}
}

func TestDecideInstructionPreservesNonEmptyCallAIKeywords(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CallAIKeywords = []string{"请"}

	dec, kw := cfg.DecideInstruction("请停止")
	if dec != InstructionDecisionCallAI || kw != "请" {
		t.Fatalf("expected CallAI(请), got %v(%q)", dec, kw)
	}

	dec, kw = cfg.DecideInstruction("停止")
	if dec != InstructionDecisionInterruptOnly || kw != "停止" {
		t.Fatalf("expected InterruptOnly(停止), got %v(%q)", dec, kw)
	}

	dec, kw = cfg.DecideInstruction("给我讲个故事")
	if dec != InstructionDecisionIgnore || kw != "" {
		t.Fatalf("expected Ignore(), got %v(%q)", dec, kw)
	}
}
