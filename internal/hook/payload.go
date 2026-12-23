package hook

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/jymchng/remote-subagent-plugin/internal/agent"
)

// Payload is the part of a Claude Code hook payload RSAP reads. The recorded real payloads
// are in testdata/captured (PRD-14 P14-R2a). Unknown fields are ignored and fields of the
// wrong JSON type are left at their zero value, so a Claude Code upgrade cannot make the
// decoder fail.
type Payload struct {
	SessionID      string    `json:"session_id"`
	TranscriptPath string    `json:"transcript_path"`
	Cwd            string    `json:"cwd"`
	PermissionMode string    `json:"permission_mode"`
	HookEventName  string    `json:"hook_event_name"`
	ToolName       string    `json:"tool_name"`
	ToolUseID      string    `json:"tool_use_id"`
	AgentID        string    `json:"agent_id"`   // set when the hook fires inside a subagent
	AgentType      string    `json:"agent_type"` // idem
	Source         string    `json:"source"`     // SessionStart: startup|resume|clear|compact|fork
	ToolInput      ToolInput `json:"tool_input"`

	// Disabled is set by the transport (header or process environment), never decoded:
	// RSAP_DISABLE=1 in the calling session (REQUIREMENTS: remote sessions never proxy).
	Disabled bool `json:"-"`
	// SpawnDepth is RSAP_SPAWN_DEPTH of the calling session ("" when unset). RSAP sets it, through --settings, in every
	// session it starts: the levels that session may start itself (PRD-29).
	SpawnDepth string `json:"-"`
}

// ToolInput is the Agent tool's input as it reaches the hook. Claude Code has already
// dropped fields it does not know, so there is no `machine` here (P14-R2a).
type ToolInput struct {
	Description     string `json:"description"`
	Prompt          string `json:"prompt"`
	SubagentType    string `json:"subagent_type"`
	Model           string `json:"model"` // enum sonnet|opus|haiku|fable
	Name            string `json:"name"`
	Mode            string `json:"mode"`
	RunInBackground bool   `json:"run_in_background"`
}

// DecodePayload decodes a hook payload. Type mismatches inside it are tolerated.
func DecodePayload(b []byte) (Payload, error) {
	var p Payload
	if err := json.Unmarshal(b, &p); err != nil {
		var ute *json.UnmarshalTypeError
		if !errors.As(err, &ute) {
			return Payload{}, err
		}
	}
	return p, nil
}

// Kind says which RSAP subagent type a call names.
type Kind int

const (
	KindNone Kind = iota
	KindLocal
	KindRemote
)

func (k Kind) String() string {
	switch k {
	case KindLocal:
		return "LocalClaudeSession"
	case KindRemote:
		return "RemoteClaudeSession"
	}
	return ""
}

// MatchType maps a subagent_type to one of ours. It is case-insensitive and takes the part
// after the last ':' so the namespaced `plugin:LocalClaudeSession` form matches (the v1
// code does the same). The names are the ones in rsap/local.py: "remote" and
// "remotesession" are the old Remote aliases.
func MatchType(subagentType string) Kind {
	s := subagentType
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		s = s[i+1:]
	}
	switch s = strings.ToLower(strings.TrimSpace(s)); s {
	case "localclaudesession", "local":
		return KindLocal
	case "remoteclaudesession", "remote", "remotesession":
		return KindRemote
	}
	k, _ := matchOther(s)
	return k
}

// matchOther recognises the types of the other coding agents: LocalCodexSession, RemoteFdxSession and so on (PRD-37).
func matchOther(s string) (Kind, string) {
	k := KindNone
	rest, ok := strings.CutPrefix(s, "local")
	if ok {
		k = KindLocal
	} else if rest, ok = strings.CutPrefix(s, "remote"); ok {
		k = KindRemote
	}
	rest, ok = strings.CutSuffix(rest, "session")
	if _, known := agent.Lookup(rest); k == KindNone || !ok || !known {
		return KindNone, ""
	}
	return k, rest
}

// AgentOf is the coding agent a subagent_type names, "" for Claude Code.
func AgentOf(subagentType string) string {
	_, a := matchOther(strings.ToLower(strings.TrimSpace(subagentType[strings.LastIndexByte(subagentType, ':')+1:])))
	return a
}

// TypeName is the subagent_type for a kind of session of a coding agent.
func TypeName(k Kind, with string) string {
	i, ok := agent.Lookup(with)
	if !ok {
		return k.String()
	}
	return strings.Replace(k.String(), "Claude", i.Title, 1)
}

func isAgentTool(name string) bool { return name == "Agent" || name == "Task" }
