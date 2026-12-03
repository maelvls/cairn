package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// MCP skills (SEP-2640, the extension io.modelcontextprotocol/skills,
// https://modelcontextprotocol.io/extensions/skills): mcpInstructions served
// as an Agent Skill, skill://cairn/SKILL.md, so that an assistant that keeps
// skills loads it when it needs it instead of reading the instructions once
// at the start. Its SKILL.md is a resource (resources/list, resources/read);
// skills/list and skills/get give its entry.

const (
	mcpSkillsExtension = "io.modelcontextprotocol/skills"
	mcpSkillName       = "cairn"
	mcpSkillURI        = "skill://" + mcpSkillName + "/SKILL.md"
	mcpSkillDesc       = "Publish and update artifacts on Cairn (single-page web apps with versions, a shared SQLite database and file storage per version) with the cairn tools, query their database, and act on reviewers' comments. Load before using these tools."
	mcpSkillsTTLMs     = 300_000
)

// mcpSkillMD is the skill's SKILL.md: its frontmatter, then the instructions.
var mcpSkillMD = func() []byte {
	desc, _ := json.Marshal(mcpSkillDesc) // a JSON string is a YAML double-quoted scalar
	var b bytes.Buffer
	b.WriteString("---\nname: " + mcpSkillName + "\ndescription: " + string(desc) + "\n---\n\n")
	b.WriteString(strings.TrimSpace(mcpInstructions) + "\n")
	return b.Bytes()
}()

func mcpSkillEntry() map[string]any {
	sum := sha256.Sum256(mcpSkillMD)
	return map[string]any{
		"uri":         mcpSkillURI,
		"frontmatter": map[string]any{"name": mcpSkillName, "description": mcpSkillDesc},
		"resources":   []map[string]any{{"uri": mcpSkillURI, "digest": "sha256:" + hex.EncodeToString(sum[:]), "size": len(mcpSkillMD)}},
	}
}

func mcpSkillResult(kv map[string]any) map[string]any {
	kv["resultType"] = "complete"
	kv["ttlMs"] = mcpSkillsTTLMs
	kv["cacheScope"] = "public"
	return kv
}

// mcpSkills answers resources/* and skills/*; ok is false for any other method.
func mcpSkills(method string, params json.RawMessage) (result any, rerr *rpcError, ok bool) {
	var p struct {
		URI string `json:"uri"`
	}
	json.Unmarshal(params, &p)
	switch method {
	case "resources/list":
		return map[string]any{"resources": []map[string]any{{
			"uri": mcpSkillURI, "name": mcpSkillName, "description": mcpSkillDesc, "mimeType": "text/markdown", "size": len(mcpSkillMD),
		}}}, nil, true
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": []any{}}, nil, true
	case "resources/read":
		if p.URI != mcpSkillURI {
			return nil, &rpcError{-32002, "resource not found: " + p.URI}, true
		}
		return map[string]any{"contents": []map[string]any{{"uri": mcpSkillURI, "mimeType": "text/markdown", "text": string(mcpSkillMD)}}}, nil, true
	case "skills/list":
		return mcpSkillResult(map[string]any{"skills": []any{mcpSkillEntry()}}), nil, true
	case "skills/get":
		if p.URI != mcpSkillURI {
			return nil, &rpcError{-32602, "no skill " + p.URI + " here (skills/list gives them)"}, true
		}
		return mcpSkillResult(map[string]any{"skill": mcpSkillEntry()}), nil, true
	}
	return nil, nil, false
}
