// Package mcp is the MCP server that the plugin starts in every Claude Code session (PRD-28): read and query
// operations on the mesh as ordinary tools. It speaks JSON-RPC 2.0, one message per line, on standard input and output,
// and passes every call on to the daemon. It holds no state.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

// versions of the protocol that this server speaks, the newest first. What it uses is the same in all.
var versions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

const (
	codeParse    = -32700
	codeRequest  = -32600
	codeMethod   = -32601
	codeParams   = -32602
	maxLine      = 4 << 20
	maxParallel  = 16
	serverName   = "rsap"
	instructions = "Sessions of Claude Code on this mesh of machines. To start one, use the Agent tool (LocalClaudeSession or RemoteClaudeSession); to write to one, SendMessage."
	forOthers    = "Sessions of coding agents on this mesh of machines. session_spawn starts one, session_send writes to one. Messages for you arrive as user messages that name the address of their sender."
)

// Server serves one client.
type Server struct {
	Version string
	Tools   []Tool
	All     bool // the client is another coding agent than Claude Code

	mu   sync.Mutex // of out and live
	out  io.Writer
	live map[string]context.CancelFunc
}

// Tool is one tool. Run returns what the model reads and the same as data; an error is shown to the model.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"inputSchema"`
	Annotations map[string]any  `json:"annotations,omitempty"`

	Run func(ctx context.Context, args json.RawMessage) (text string, data any, err error) `json:"-"`
}

type request struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callResult struct {
	Content    []content `json:"content"`
	Structured any       `json:"structuredContent,omitempty"`
	IsError    bool      `json:"isError,omitempty"`
}

// Serve answers requests until in ends.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	s.out, s.live = out, map[string]context.CancelFunc{}
	slots := make(chan struct{}, maxParallel)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var q request
		if err := json.Unmarshal(line, &q); err != nil {
			code := codeParse
			if json.Valid(line) {
				code = codeRequest
			}
			s.fail(json.RawMessage("null"), code, "not a JSON-RPC request")
			continue
		}
		if len(q.ID) == 0 || string(q.ID) == "null" { // a notification
			if q.Method == "notifications/cancelled" {
				var p struct {
					ID json.RawMessage `json:"requestId"`
				}
				_ = json.Unmarshal(q.Params, &p)
				s.cancel(p.ID, nil)
			}
			continue
		}
		if q.Method != "tools/call" {
			s.answer(q)
			continue
		}
		t, args, msg := s.find(q.Params)
		if msg != "" {
			s.fail(q.ID, codeParams, msg)
			continue
		}
		cctx, stop := context.WithCancel(ctx)
		key := string(q.ID)
		s.mu.Lock()
		s.live[key] = stop
		s.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer stop()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-cctx.Done():
				return
			}
			text, data, err := t.Run(cctx, args)
			// Before the reply: a client may use the ID again as soon as it has the answer, and this must not end that call.
			if !s.cancel(q.ID, cctx) {
				return // nobody waits for it
			}
			res := callResult{Content: []content{{"text", text}}, Structured: data}
			if err != nil {
				res = callResult{Content: []content{{"text", err.Error()}}, IsError: true}
			}
			s.reply(q.ID, res)
		}()
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return err
	}
	return nil
}

// cancel ends the call id. With ctx, the context of a call that has come to its end, it does nothing if that is over.
func (s *Server) cancel(id json.RawMessage, ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	stop := s.live[string(id)]
	if stop == nil || (ctx != nil && ctx.Err() != nil) {
		return false
	}
	stop()
	delete(s.live, string(id))
	return true
}

func (s *Server) find(params json.RawMessage) (t Tool, args json.RawMessage, msg string) {
	var p struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return t, nil, "malformed call"
	}
	if len(p.Args) == 0 || string(p.Args) == "null" {
		p.Args = json.RawMessage("{}")
	}
	for _, t := range s.Tools {
		if t.Name == p.Name {
			return t, p.Args, ""
		}
	}
	return t, nil, "unknown tool " + p.Name
}

func (s *Server) answer(q request) {
	switch q.Method {
	case "initialize":
		text := instructions
		if s.All {
			text = forOthers
		}
		var p struct {
			Version string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(q.Params, &p)
		v := versions[0]
		for _, x := range versions {
			if x == p.Version {
				v = x
			}
		}
		s.reply(q.ID, map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": serverName, "version": s.Version},
			"instructions":    text,
		})
	case "ping":
		s.reply(q.ID, map[string]any{})
	case "tools/list":
		s.reply(q.ID, map[string]any{"tools": s.Tools})
	default:
		s.fail(q.ID, codeMethod, "unknown method "+q.Method)
	}
}

func (s *Server) reply(id json.RawMessage, result any) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (s *Server) fail(id json.RawMessage, code int, msg string) {
	s.write(map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcError{code, msg}})
}

func (s *Server) write(v any) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b) // ends the message with a newline
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.out.Write(b.Bytes())
}
