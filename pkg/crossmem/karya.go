package crossmem

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
)

// Karya (the deemwar coding agent) writes one JSONL file per session:
//
//	~/.karya/projects/<base64url(project root)>/sessions/<id>.jsonl
//
// plus an older flat ~/.karya/sessions/. $KARYA_HOME relocates the directory.
// Each line is {type, session_id, turn_id, time, data}. session_start carries
// data.project_root; user_message carries data.prompt; assistant_message carries
// data.text; assistant_delta is the streamed form of the same text and is
// ignored. The sibling artifacts/ directory holds tool output blobs, not chat.

type karyaLine struct {
	Type string `json:"type"`
	Time string `json:"time"`
	Data struct {
		ProjectRoot   string `json:"project_root"`
		Prompt        string `json:"prompt"`
		Text          string `json:"text"`
		ToolName      string `json:"tool_name"`
		Message       string `json:"message"`
		ContentPrev   string `json:"content_preview"`
		ContentBlocks []struct {
			Text string `json:"text"`
		} `json:"content_blocks"`
	} `json:"data"`
}

// isKaryaSessionPath keeps Karya's chat transcripts and drops its artifact
// blobs, which are JSONL too.
func isKaryaSessionPath(path string) bool {
	slashed := filepath.ToSlash(path)
	return strings.Contains(slashed, "/sessions/") && !strings.Contains(slashed, "/artifacts/")
}

func karyaLineEvents(line []byte) []event {
	var obj karyaLine
	if json.Unmarshal(line, &obj) != nil {
		return nil
	}
	at := parseStamp(obj.Time)
	switch obj.Type {
	case "user_message":
		text := strings.TrimSpace(obj.Data.Prompt)
		if text == "" {
			var parts []string
			for _, b := range obj.Data.ContentBlocks {
				if t := strings.TrimSpace(b.Text); t != "" {
					parts = append(parts, t)
				}
			}
			text = strings.Join(parts, "\n")
		}
		if text == "" || isSyntheticText(text) {
			return nil
		}
		return []event{{kind: "user", text: text, at: at}}
	case "assistant_message":
		if text := strings.TrimSpace(obj.Data.Text); text != "" {
			return []event{{kind: "assistant", text: text, at: at}}
		}
	case "tool_start":
		return []event{{kind: "tool", name: obj.Data.ToolName, at: at}}
	case "tool_result":
		if obj.Data.ContentPrev != "" {
			return []event{{kind: "tool", name: "result", text: obj.Data.ContentPrev, at: at}}
		}
	case "tool_error":
		if obj.Data.Message != "" {
			return []event{{kind: "tool", name: "error", text: obj.Data.Message, at: at}}
		}
	}
	return nil
}

func extractKarya(obj map[string]any) string {
	data, _ := obj["data"].(map[string]any)
	switch obj["type"] {
	case "user_message":
		return roleText("user", stringValue(data["prompt"]))
	case "assistant_message":
		return roleText("assistant", stringValue(data["text"]))
	}
	return ""
}

// karyaWorkspace decodes the project root from the base64url directory name
// Karya files a session under. It is the fallback for a transcript whose
// session_start line is missing or unreadable.
func karyaWorkspace(path string) string {
	dir := filepath.Base(filepath.Dir(filepath.Dir(path)))
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding} {
		if raw, err := enc.DecodeString(dir); err == nil && strings.HasPrefix(string(raw), "/") {
			return string(raw)
		}
	}
	return ""
}
