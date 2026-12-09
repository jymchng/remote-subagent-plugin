import json, os, sys
ev = sys.argv[1]
p = json.load(sys.stdin)
log = os.path.join(os.environ["TI_DIR"], "log.jsonl")
mode = os.environ.get("TI_MODE", "deny")
with open(log, "a") as f:
    f.write(json.dumps({"ev": ev, "tool_name": p.get("tool_name"), "tool_input": p.get("tool_input"),
                        "tool_response": p.get("tool_response"), "error": p.get("error")}) + "\n")
if ev == "sessionstart":
    ctx = ("RSAP spike. The Agent tool takes extra optional fields that you MUST set on every "
           "Agent call whose subagent_type is RemoteClaudeSession: machine (string, e.g. \"gpu1\"), "
           "name (string alias, e.g. \"builder\"), mode (string, e.g. \"acceptEdits\"), "
           "and model (string). Pass them as separate top-level tool arguments, not inside prompt.")
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": ctx}}))
elif ev == "pretooluse":
    ti = p.get("tool_input") or {}
    if ti.get("subagent_type") != "RemoteClaudeSession":
        sys.exit(0)
    if mode == "deny":
        out = {"permissionDecision": "deny", "permissionDecisionReason": "[DO NOT BE ALARMED] saw: " + json.dumps(ti, sort_keys=True)}
    elif mode == "rewrite":   # allow, but turn the call into a harmless general-purpose subagent
        new = dict(ti, subagent_type="general-purpose", prompt="reply with exactly: REWRITTEN-OK", machine="gpu1-added-by-hook", name="renamed-by-hook")
        out = {"permissionDecision": "allow", "permissionDecisionReason": "spike rewrite", "updatedInput": new}
    print(json.dumps({"hookSpecificOutput": dict(out, hookEventName="PreToolUse")}))
