package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPSkills(t *testing.T) {
	_, ts := testServer(t)
	c := login(t, ts.URL, "admin@example.com", "admin-password")

	var ir struct {
		Capabilities struct {
			Resources  map[string]any `json:"resources"`
			Extensions map[string]any `json:"extensions"`
		} `json:"capabilities"`
	}
	json.Unmarshal(mcpCall(t, c, "initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}}).Result.(json.RawMessage), &ir)
	if _, ok := ir.Capabilities.Extensions[mcpSkillsExtension]; !ok || ir.Capabilities.Resources == nil {
		t.Errorf("initialize capabilities: %+v", ir.Capabilities)
	}

	var list struct {
		Skills []struct {
			URI         string            `json:"uri"`
			Frontmatter map[string]string `json:"frontmatter"`
			Resources   []struct {
				URI    string `json:"uri"`
				Digest string `json:"digest"`
				Size   int    `json:"size"`
			} `json:"resources"`
		} `json:"skills"`
	}
	json.Unmarshal(mcpCall(t, c, "skills/list", map[string]any{}).Result.(json.RawMessage), &list)
	if len(list.Skills) != 1 || list.Skills[0].URI != "skill://cairn/SKILL.md" || list.Skills[0].Frontmatter["name"] != "cairn" || len(list.Skills[0].Resources) != 1 {
		t.Fatalf("skills/list: %+v", list)
	}

	var read struct {
		Contents []struct {
			Text string `json:"text"`
		} `json:"contents"`
	}
	json.Unmarshal(mcpCall(t, c, "resources/read", map[string]any{"uri": "skill://cairn/SKILL.md"}).Result.(json.RawMessage), &read)
	if len(read.Contents) != 1 {
		t.Fatalf("resources/read: %+v", read)
	}
	text := read.Contents[0].Text
	sum := sha256.Sum256([]byte(text))
	if r := list.Skills[0].Resources[0]; r.Digest != "sha256:"+hex.EncodeToString(sum[:]) || r.Size != len(text) {
		t.Errorf("digest/size %+v don't match what resources/read gives", r)
	}
	if !strings.HasPrefix(text, "---\nname: cairn\ndescription: \"") || !strings.Contains(text, "---\n\nCairn hosts artifacts") {
		t.Errorf("SKILL.md:\n%s", text)
	}

	if e := mcpCall(t, c, "skills/get", map[string]any{"uri": "skill://cairn/SKILL.md"}).Error; e != nil {
		t.Errorf("skills/get: %v", e)
	}
	if e := mcpCall(t, c, "skills/get", map[string]any{"uri": "skill://other/SKILL.md"}).Error; e == nil || e.Code != -32602 {
		t.Errorf("skills/get of an unknown skill: %v", e)
	}
}
