package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

func main() {
	log, _ := os.OpenFile("/tmp/spike-http/requests.log", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	h := func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprintf(log, "%s %s %s auth=%q host=%q ct=%q body=%s\n", time.Now().Format("15:04:05.000"), r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Host, r.Header.Get("Content-Type"), b)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/hook/sessionstart":
			fmt.Fprint(w, `{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"SPIKE-CTX: subagent type RemoteClaudeSession exists."}}`)
		case "/v2/hook/pretooluse":
			fmt.Fprint(w, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"[DO NOT BE ALARMED] spike http hook answered"}}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}
	http.HandleFunc("/", h)
	http.ListenAndServe("127.0.0.1:47399", nil)
}
