package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// toolResultLimit caps a stored tool_result, in runes (same as claude-recall).
const toolResultLimit = 10000

type rawLine struct {
	Type              string  `json:"type"`
	UUID              string  `json:"uuid"`
	ParentUUID        *string `json:"parentUuid"`
	LogicalParentUUID *string `json:"logicalParentUuid"`
	SessionID         string  `json:"sessionId"`
	Cwd               string  `json:"cwd"`
	Version           string  `json:"version"`
	Timestamp         string  `json:"timestamp"`
	IsSidechain       bool    `json:"isSidechain"`
	IsMeta            bool    `json:"isMeta"`
	IsCompactSummary  bool    `json:"isCompactSummary"`
	CustomTitle       string  `json:"customTitle"`
	AITitle           string  `json:"aiTitle"`
	Origin            *struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Message *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type rawBlock struct {
	Type      string          `json:"type"`
	Text      json.RawMessage `json:"text"`
	Thinking  json.RawMessage `json:"thinking"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Source    *struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

type node struct {
	UUID     string
	Parent   string
	IsPrompt bool
}

type message struct {
	UUID       string
	Parent     string
	BlockIndex int
	Role       string
	BlockType  string // text, thinking, tool_use, tool_result, meta, compact_summary
	Content    string
	ToolName   string
	ToolUseID  string
	IsError    bool
	Timestamp  string
}

type image struct {
	MessageUUID string
	Index       int
	MediaType   string
	Data        []byte
}

// parsedLine is what one transcript line contributes.
type parsedLine struct {
	Type        string
	Node        *node
	Messages    []message
	Images      []image
	SessionID   string
	Cwd         string
	Version     string
	Timestamp   string // set for user/assistant lines only
	FirstText   string // user text, for first_prompt
	CustomTitle string
	AITitle     string
}

// parseLine parses one JSONL line. ok is false when the line is not JSON.
func parseLine(b []byte) (p parsedLine, ok bool) {
	var l rawLine
	if err := json.Unmarshal(b, &l); err != nil {
		return p, false
	}
	p.Type = l.Type
	switch l.Type {
	case "custom-title":
		p.CustomTitle = l.CustomTitle
		return p, true
	case "ai-title":
		p.AITitle = l.AITitle
		return p, true
	}
	if l.IsSidechain {
		return p, true
	}
	parent := ""
	if l.ParentUUID != nil {
		parent = *l.ParentUUID
	} else if l.LogicalParentUUID != nil {
		// compact_boundary starts a new chain; its logical parent links it
		// to the pre-compact conversation.
		parent = *l.LogicalParentUUID
	}
	if l.UUID != "" {
		p.Node = &node{UUID: l.UUID, Parent: parent}
	}
	if l.Type != "user" && l.Type != "assistant" {
		return p, true
	}
	p.SessionID, p.Cwd, p.Version, p.Timestamp = l.SessionID, l.Cwd, l.Version, l.Timestamp
	if l.UUID == "" || l.Message == nil || len(l.Message.Content) == 0 || string(l.Message.Content) == "null" {
		return p, true
	}
	role, content, ts := l.Message.Role, l.Message.Content, l.Timestamp
	if role == "" {
		role = l.Type
	}
	base := message{UUID: l.UUID, Parent: parent, Role: role, Timestamp: ts}

	// Slash command and skill expansions, injected context and background
	// task notifications fold into one meta message (as claude-recall).
	if l.IsMeta || (l.Origin != nil && l.Origin.Kind == "task-notification") {
		if t := extractText(content); t != "" {
			m := base
			m.BlockType, m.Content = "meta", t
			p.Messages = append(p.Messages, m)
		}
		return p, true
	}
	if l.IsCompactSummary {
		if t := extractText(content); t != "" {
			m := base
			m.BlockType, m.Content = "compact_summary", t
			p.Messages = append(p.Messages, m)
		}
		return p, true
	}

	var s string
	if json.Unmarshal(content, &s) == nil {
		if t := strings.TrimSpace(s); t != "" {
			m := base
			m.BlockType, m.Content = "text", t
			p.Messages = append(p.Messages, m)
			if l.Type == "user" {
				p.FirstText = t
				p.Node.IsPrompt = true
			}
		}
		return p, true
	}
	var blocks []json.RawMessage
	if json.Unmarshal(content, &blocks) != nil {
		return p, true
	}
	hasText, hasToolResult, imgIdx := false, false, 0
	for i, raw := range blocks {
		var b rawBlock
		if json.Unmarshal(raw, &b) != nil {
			continue
		}
		m := base
		m.BlockIndex = i
		switch b.Type {
		case "text":
			t := strings.TrimSpace(jsonString(b.Text))
			if t == "" {
				continue
			}
			m.BlockType, m.Content = "text", t
			if l.Type == "user" && p.FirstText == "" {
				p.FirstText = t
			}
			hasText = true
		case "thinking":
			t := strings.TrimSpace(jsonString(b.Thinking))
			if t == "" {
				continue
			}
			m.BlockType, m.Content = "thinking", t
		case "tool_use":
			input := ""
			if len(b.Input) > 0 && string(b.Input) != "null" {
				input = string(b.Input)
			}
			name := b.Name
			if name == "" {
				name = "unknown"
			}
			m.BlockType, m.Content, m.ToolName, m.ToolUseID = "tool_use", input, name, b.ID
		case "tool_result":
			t := extractText(b.Content)
			if utf8.RuneCountInString(t) > toolResultLimit {
				t = string([]rune(t)[:toolResultLimit]) + "\n... (truncated)"
			}
			m.BlockType, m.Content, m.ToolUseID, m.IsError = "tool_result", t, b.ToolUseID, b.IsError
			hasToolResult = true
		case "image":
			if b.Source != nil && b.Source.Type == "base64" {
				if data, err := base64.StdEncoding.DecodeString(b.Source.Data); err == nil {
					p.Images = append(p.Images, image{MessageUUID: l.UUID, Index: imgIdx, MediaType: b.Source.MediaType, Data: data})
					imgIdx++
				}
			}
			continue
		default:
			continue
		}
		p.Messages = append(p.Messages, m)
	}
	if l.Type == "user" && hasText && !hasToolResult {
		p.Node.IsPrompt = true
	}
	if !p.Node.IsPrompt {
		p.FirstText = ""
	}
	return p, true
}

func jsonString(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// extractText returns a content value's text: the string itself, or its
// text blocks joined by newlines.
func extractText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var blocks []rawBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			if t := jsonString(b.Text); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
