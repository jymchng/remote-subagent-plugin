package meshproto

// Reading a session's transcript from another machine (PRD-27). The machine that has the session finds the records,
// renders and redacts them; the one that asks says how far it has got, so an answer that was lost is asked for again.

// LogRequest asks for the next part of a session's transcript. It travels in a workspace request.
type LogRequest struct {
	// Stream names one reader, a random string. A second request of the same reader replaces the first.
	Stream string `json:"stream"`
	N      int    `json:"n,omitempty"`    // start with the last N records
	Turn   int    `json:"turn,omitempty"` // only this turn, from 1
	Raw    bool   `json:"raw,omitempty"`  // the lines of the file, unchanged
	Follow bool   `json:"follow,omitempty"`
	WaitMS int64  `json:"wait_ms,omitempty"` // with Follow: hold the request so long for something new
	Close  bool   `json:"close,omitempty"`   // the reader has gone
	// At is where the reader is, nil at first. It is the At of the last reply.
	At *LogCursor `json:"at,omitempty"`
}

// LogCursor is a place in a transcript. Sum is of the bytes before Off, which shows whether the file is still the same up
// to there. Marks are earlier ends of records: when it is not, the reader goes on from the last one that still holds.
type LogCursor struct {
	Off   int64     `json:"off"`
	Sum   uint64    `json:"sum,omitempty"`
	End   int64     `json:"end,omitempty"` // without Follow: stop here
	Marks []LogMark `json:"marks,omitempty"`
}

// LogMark is the end of a record.
type LogMark struct {
	Off int64  `json:"off"`
	Sum uint64 `json:"sum"`
}

// LogReply is a part of a transcript: text, or with Raw bytes of the file.
type LogReply struct {
	Data []byte    `json:"data,omitempty"`
	At   LogCursor `json:"at"`
	Done bool      `json:"done,omitempty"` // that was all
	// Replaced: the file is not the one read so far. Data goes on after the last mark that both have.
	Replaced bool `json:"replaced,omitempty"`
}
