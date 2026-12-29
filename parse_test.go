package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func mustParse(t *testing.T, s string) parsedLine {
	t.Helper()
	p, ok := parseLine([]byte(s))
	if !ok {
		t.Fatalf("not parsed: %s", s)
	}
	return p
}

func TestParseLineKinds(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		types      string // block types joined by a comma
		content    string // of the first message
		prompt     bool
		firstText  string
	}{
		{"string prompt", `{"type":"user","uuid":"u","message":{"role":"user","content":" hi "}}`,
			"text", "hi", true, "hi"},
		{"block prompt", `{"type":"user","uuid":"u","message":{"role":"user","content":[{"type":"text","text":"hi"},{"type":"text","text":"there"}]}}`,
			"text,text", "hi", true, "hi"},
		{"assistant string", `{"type":"assistant","uuid":"u","message":{"role":"assistant","content":"yes"}}`,
			"text", "yes", false, ""},
		{"assistant blocks", `{"type":"assistant","uuid":"u","message":{"content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":" "},{"type":"tool_use","name":"Bash","id":"t","input":{"command":"ls"}},{"type":"future"}]}}`,
			"thinking,tool_use", "hmm", false, ""},
		{"tool result with text", `{"type":"user","uuid":"u","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},{"type":"text","text":"note"}]}}`,
			"tool_result,text", "a\nb", false, ""},
		{"meta", `{"type":"user","uuid":"u","isMeta":true,"message":{"content":"injected"}}`,
			"meta", "injected", false, ""},
		{"task notification", `{"type":"user","uuid":"u","origin":{"kind":"task-notification"},"message":{"content":"done"}}`,
			"meta", "done", false, ""},
		{"compact summary", `{"type":"user","uuid":"u","isCompactSummary":true,"message":{"content":"summary"}}`,
			"compact_summary", "summary", false, ""},
		{"null content", `{"type":"user","uuid":"u","message":{"content":null}}`, "", "", false, ""},
		{"system line", `{"type":"system","uuid":"u"}`, "", "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mustParse(t, tc.line)
			var types []string
			for _, m := range p.Messages {
				types = append(types, m.BlockType)
			}
			if got := strings.Join(types, ","); got != tc.types {
				t.Fatalf("block types %q, want %q", got, tc.types)
			}
			if len(p.Messages) > 0 && p.Messages[0].Content != tc.content {
				t.Errorf("content %q, want %q", p.Messages[0].Content, tc.content)
			}
			if p.Node == nil || p.Node.IsPrompt != tc.prompt {
				t.Errorf("node %+v, want IsPrompt %v", p.Node, tc.prompt)
			}
			if p.FirstText != tc.firstText {
				t.Errorf("first text %q, want %q", p.FirstText, tc.firstText)
			}
		})
	}
}

func TestParseLineToolFields(t *testing.T) {
	p := mustParse(t, `{"type":"assistant","uuid":"u","message":{"content":[{"type":"text","text":"x"},{"type":"tool_use","name":"Bash","id":"t1","input":{"command":"ls"}}]}}`)
	m := p.Messages[1]
	if m.BlockIndex != 1 || m.Role != "assistant" || m.ToolName != "Bash" || m.ToolUseID != "t1" || m.Content != `{"command":"ls"}` {
		t.Errorf("tool_use = %+v", m)
	}
	p = mustParse(t, `{"type":"user","uuid":"u","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"failed"}]}}`)
	if m := p.Messages[0]; m.ToolUseID != "t1" || !m.IsError || m.Content != "failed" {
		t.Errorf("tool_result = %+v", m)
	}
}

func TestParseLineTruncatesToolResult(t *testing.T) {
	const suffix = "\n... (truncated)"
	for _, n := range []int{toolResultLimit, toolResultLimit + 1} {
		p := mustParse(t, `{"type":"user","uuid":"u","message":{"content":[{"type":"tool_result","content":"`+strings.Repeat("あ", n)+`"}]}}`)
		body, cut := strings.CutSuffix(p.Messages[0].Content, suffix)
		if cut != (n > toolResultLimit) || utf8.RuneCountInString(body) != toolResultLimit {
			t.Errorf("%d runes: truncated %v, kept %d", n, cut, utf8.RuneCountInString(body))
		}
	}
}

func TestParseLineSpecialLines(t *testing.T) {
	if _, ok := parseLine([]byte(`{broken`)); ok {
		t.Error("broken JSON was accepted")
	}
	if p := mustParse(t, `{"type":"user","uuid":"u","isSidechain":true,"message":{"content":"sub"}}`); p.Node != nil || len(p.Messages) != 0 {
		t.Errorf("sidechain line was kept: %+v", p)
	}
	if p := mustParse(t, `{"type":"ai-title","aiTitle":"T"}`); p.AITitle != "T" {
		t.Errorf("ai title %q", p.AITitle)
	}
	if p := mustParse(t, `{"type":"system","uuid":"u","parentUuid":null,"logicalParentUuid":"before"}`); p.Node.Parent != "before" {
		t.Errorf("compact boundary parent %q", p.Node.Parent)
	}
	p := mustParse(t, `{"type":"user","uuid":"u","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]}}`)
	if len(p.Images) != 1 || string(p.Images[0].Data) != "hi" || p.Images[0].MediaType != "image/png" {
		t.Errorf("images = %+v", p.Images)
	}
}
