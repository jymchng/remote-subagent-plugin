package hook

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jymchng/remote-subagent-plugin/internal/entity"
)

func fixedOpts() ParseOptions {
	return ParseOptions{LocalMachine: "box", Rand: func() string { return "ab12" }}
}

func TestParseCallTable(t *testing.T) {
	type want struct {
		alias, model, mode, agent, machine, cwd, task, title string
		wait                                                 time.Duration
		minRAM, minDisk                                      int64
		tags, exclude                                        []string
		legacy                                               bool
	}
	tests := []struct {
		name string
		kind Kind
		in   ToolInput
		perm string
		want want
	}{
		{
			name: "defaults", kind: KindLocal,
			in:   ToolInput{Description: "x", Prompt: "do the thing"},
			want: want{alias: "box-local-ab12", mode: "auto", wait: DefaultWait, task: "do the thing", title: "x"},
		},
		{
			name: "all flags on two lines", kind: KindRemote,
			in: ToolInput{Prompt: "--machine auto --name builder --model claude-sonnet-5-5 --mode plan\n" +
				"--agent Explore --cwd /tmp/w --wait 5 --min-ram 16g --min-disk 512m --tag gpu --tag fast,arm --exclude m1\n" +
				"Build a FastAPI URL shortener\nsecond line"},
			want: want{alias: "builder", model: "claude-sonnet-5-5", mode: "plan", agent: "Explore", machine: "auto",
				cwd: "/tmp/w", wait: 5 * time.Second, minRAM: 16 << 30, minDisk: 512 << 20,
				tags: []string{"gpu", "fast", "arm"}, exclude: []string{"m1"},
				task: "Build a FastAPI URL shortener\nsecond line"},
		},
		{
			name: "equals form and quotes", kind: KindLocal,
			in:   ToolInput{Prompt: "--name=\"my-worker\" --cwd '/tmp/a b' --model=opus\nhi"},
			want: want{alias: "my-worker", model: "opus", mode: "auto", cwd: "/tmp/a b", wait: DefaultWait, task: "hi"},
		},
		{
			name: "blank line ends the block", kind: KindLocal,
			in:   ToolInput{Prompt: "--name a1\n\n--not-a-flag in the task"},
			want: want{alias: "a1", mode: "auto", wait: DefaultWait, task: "--not-a-flag in the task"},
		},
		{
			name: "double dash terminator", kind: KindLocal,
			in:   ToolInput{Prompt: "--name a1\n--\n--model is text now"},
			want: want{alias: "a1", mode: "auto", wait: DefaultWait, task: "--model is text now"},
		},
		{
			name: "native fields", kind: KindLocal,
			in:   ToolInput{Prompt: "go", Name: "Native Name", Mode: "acceptEdits", Model: "haiku"},
			want: want{alias: "native-name", model: "haiku", mode: "acceptEdits", wait: DefaultWait, task: "go"},
		},
		{
			name: "prompt full model id wins over native alias", kind: KindLocal,
			in:   ToolInput{Prompt: "--model claude-opus-5-5\ngo", Model: "sonnet", Name: "n1", Mode: "plan"},
			want: want{alias: "n1", model: "claude-opus-5-5", mode: "plan", wait: DefaultWait, task: "go"},
		},
		{
			name: "prompt flag wins over native name and mode", kind: KindLocal,
			in:   ToolInput{Prompt: "--name fromprompt --mode default\ngo", Name: "native", Mode: "plan"},
			want: want{alias: "fromprompt", mode: "default", wait: DefaultWait, task: "go"},
		},
		{
			name: "machine from description prefix", kind: KindRemote,
			in:   ToolInput{Description: "gpu1: train it", Prompt: "go"},
			want: want{alias: "box-remote-ab12", machine: "gpu1", mode: "auto", wait: DefaultWait, task: "go", title: "train it"},
		},
		{
			name: "description prefix is not used on Local", kind: KindLocal,
			in:   ToolInput{Description: "gpu1: train it", Prompt: "go"},
			want: want{alias: "box-local-ab12", mode: "auto", wait: DefaultWait, task: "go", title: "gpu1: train it"},
		},
		{
			name: "prompt machine beats description machine", kind: KindRemote,
			in:   ToolInput{Description: "gpu1: t", Prompt: "--machine gpu2\ngo"},
			want: want{alias: "box-remote-ab12", machine: "gpu2", mode: "auto", wait: DefaultWait, task: "go", title: "t"},
		},
		{
			name: "flags in description", kind: KindRemote,
			in:   ToolInput{Description: "--machine gpu3 --name w9\nshort title", Prompt: "go"},
			want: want{alias: "w9", machine: "gpu3", mode: "auto", wait: DefaultWait, task: "go", title: "short title"},
		},
		{
			name: "legacy syntax", kind: KindRemote,
			in: ToolInput{Prompt: "on:gpu1 [model:claude-sonnet-5-5] agent:Explore build it"},
			want: want{alias: "box-remote-ab12", machine: "gpu1", model: "claude-sonnet-5-5", agent: "Explore", mode: "auto",
				wait: DefaultWait, task: "build it", legacy: true},
		},
		{
			name: "background returns at once", kind: KindLocal,
			in:   ToolInput{Prompt: "go", RunInBackground: true},
			want: want{alias: "box-local-ab12", mode: "auto", wait: 0, task: "go"},
		},
		{
			name: "explicit wait overrides background", kind: KindLocal,
			in:   ToolInput{Prompt: "--wait 7\ngo", RunInBackground: true},
			want: want{alias: "box-local-ab12", mode: "auto", wait: 7 * time.Second, task: "go"},
		},
		{
			name: "plan caller keeps plan", kind: KindLocal, perm: "plan",
			in:   ToolInput{Prompt: "go"},
			want: want{alias: "box-local-ab12", mode: "plan", wait: DefaultWait, task: "go"},
		},
		{
			name: "acceptEdits caller still gets auto", kind: KindLocal, perm: "acceptEdits",
			in:   ToolInput{Prompt: "go"},
			want: want{alias: "box-local-ab12", mode: "auto", wait: DefaultWait, task: "go"},
		},
		{
			name: "label in name is stripped", kind: KindLocal,
			in:   ToolInput{Prompt: "go", Name: "[LOCAL] builder"},
			want: want{alias: "builder", mode: "auto", wait: DefaultWait, task: "go"},
		},
		{
			name: "wait is capped", kind: KindLocal,
			in:   ToolInput{Prompt: "--wait 99999\ngo"},
			want: want{alias: "box-local-ab12", mode: "auto", wait: MaxWait, task: "go"},
		},
		{
			name: "task that merely starts with dashes in prose", kind: KindLocal,
			in:   ToolInput{Prompt: "-- explain this\n--name x"},
			want: want{alias: "box-local-ab12", mode: "auto", wait: DefaultWait, task: "-- explain this\n--name x"},
		},
		{
			name: "quoted value starting with dashes", kind: KindLocal,
			in:   ToolInput{Prompt: "--cwd '--odd'\ngo"},
			want: want{alias: "box-local-ab12", mode: "auto", cwd: "--odd", wait: DefaultWait, task: "go"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := fixedOpts()
			o.PermissionMode = tt.perm
			c, err := ParseCall(tt.kind, tt.in, o)
			if err != nil {
				t.Fatal(err)
			}
			got := want{c.Alias, c.Model, c.Mode, c.Agent, c.Machine, c.Cwd, c.Task, c.Title, c.Wait, c.MinRAM, c.MinDisk, c.Tags, c.Exclude, c.Legacy}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tt.want)
			}
			if err := entity.ValidAlias(c.Alias); err != nil {
				t.Fatalf("alias %q invalid: %v", c.Alias, err)
			}
		})
	}
}

func TestParseCallErrors(t *testing.T) {
	tests := []struct {
		name     string
		kind     Kind
		in       ToolInput
		code     string
		contains []string
	}{
		{"unknown flag lists valid ones", KindLocal, ToolInput{Prompt: "--bogus 1\ngo"}, CodeUnknownFlag,
			[]string{"--bogus", "--machine", "--name", "--model", "--mode", "--agent", "--cwd", "--wait", "--min-ram", "--min-disk", "--tag", "--exclude"}},
		{"machine on local", KindLocal, ToolInput{Prompt: "--machine gpu1\ngo"}, CodeMachineOnLoc, []string{"LocalClaudeSession", "caller's machine"}},
		{"machine on local via equals", KindLocal, ToolInput{Prompt: "--machine=auto\ngo"}, CodeMachineOnLoc, nil},
		{"machine on local via legacy on:", KindLocal, ToolInput{Prompt: "on:gpu1 go"}, CodeMachineOnLoc, nil},
		{"reserved alias", KindLocal, ToolInput{Prompt: "--name rsap\ngo"}, CodeBadAlias, []string{"rsap"}},
		{"bad alias chars", KindLocal, ToolInput{Prompt: "go", Name: "a/b"}, CodeBadAlias, nil},
		{"alias too long", KindLocal, ToolInput{Prompt: "go", Name: strings.Repeat("a", 33)}, CodeBadAlias, nil},
		{"missing value", KindLocal, ToolInput{Prompt: "--name\ngo"}, CodeBadValue, []string{"--name"}},
		{"value is a flag", KindLocal, ToolInput{Prompt: "--name --model x\ngo"}, CodeBadValue, nil},
		{"stray word in flag line", KindLocal, ToolInput{Prompt: "--name a b\ngo"}, CodeBadValue, []string{"quote"}},
		{"unterminated quote", KindLocal, ToolInput{Prompt: "--cwd '/tmp/a\ngo"}, CodeBadValue, []string{"quote"}},
		{"bad wait", KindLocal, ToolInput{Prompt: "--wait soon\ngo"}, CodeBadValue, nil},
		{"negative wait", KindLocal, ToolInput{Prompt: "--wait -3\ngo"}, CodeBadValue, nil},
		{"bad size", KindRemote, ToolInput{Prompt: "--min-ram lots\ngo"}, CodeBadValue, nil},
		{"bad machine name", KindRemote, ToolInput{Prompt: "--machine 'A B'\ngo"}, CodeBadValue, nil},
		{"bad mode", KindLocal, ToolInput{Prompt: "--mode 'a b'\ngo"}, CodeBadValue, nil},
		{"empty task", KindLocal, ToolInput{Prompt: "--name a1"}, CodeEmptyTask, nil},
		{"empty prompt", KindLocal, ToolInput{}, CodeEmptyTask, nil},
		{"bad tag", KindRemote, ToolInput{Prompt: "--tag 'A B'\ngo"}, CodeBadValue, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseCall(tt.kind, tt.in, fixedOpts())
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("want *Error, got %v", err)
			}
			if e.Code != tt.code {
				t.Fatalf("code = %s (%s), want %s", e.Code, e.Msg, tt.code)
			}
			for _, s := range tt.contains {
				if !strings.Contains(e.Msg, s) {
					t.Errorf("message %q lacks %q", e.Msg, s)
				}
			}
		})
	}
}

func TestDefaultAliasLength(t *testing.T) {
	long := strings.Repeat("a", 32)
	a := defaultAlias(long, KindLocal, "ff00")
	if len(a) > 32 || entity.ValidAlias(a) != nil {
		t.Fatalf("alias %q invalid", a)
	}
	if a := defaultAlias("my-host-", KindRemote, "zz"); entity.ValidAlias(a) != nil {
		t.Fatalf("alias %q invalid", a)
	}
	if a := defaultAlias("Bad Host", KindLocal, ""); entity.ValidAlias(a) != nil {
		t.Fatalf("alias %q invalid", a)
	}
}

func TestMatchType(t *testing.T) {
	for in, want := range map[string]Kind{
		"LocalClaudeSession": KindLocal, "localclaudesession": KindLocal, "LOCAL": KindLocal, "local": KindLocal,
		"rsap:LocalClaudeSession": KindLocal, "a:b:local": KindLocal,
		"RemoteClaudeSession": KindRemote, "remote": KindRemote, "plugin:RemoteClaudeSession": KindRemote,
		"general-purpose": KindNone, "": KindNone, "Explore": KindNone, "local:x": KindNone, "locals": KindNone,
	} {
		if got := MatchType(in); got != want {
			t.Errorf("MatchType(%q) = %v, want %v", in, got, want)
		}
	}
}

func FuzzParseCall(f *testing.F) {
	for _, s := range []string{
		"", "go", "--name a\ngo", "--name=\"a b\" --model x\n\ngo", "on:m model:x agent:y z", "--machine auto\n--tag a,b,c\nt",
		"--cwd '", "--\n--", "-- --", "--name \"\\\"", "--wait 1e400\nx", "--min-ram 99999999999999999999g\nx", "\r\n--name a\r\nb",
		"--name rsap\nx", "--name ÀÉ\nx", "[model:", "--=\nx", "--a=b=c\nx", "\x00--name x\ny",
	} {
		f.Add(s, s, s, "a", "b")
	}
	f.Fuzz(func(t *testing.T, prompt, desc, name, mode, model string) {
		for _, kind := range []Kind{KindLocal, KindRemote} {
			c, err := ParseCall(kind, ToolInput{Prompt: prompt, Description: desc, Name: name, Mode: mode, Model: model}, fixedOpts())
			if err != nil {
				var e *Error
				if !errors.As(err, &e) || e.Code == "" {
					t.Fatalf("error without code: %v", err)
				}
				continue
			}
			if err := entity.ValidAlias(c.Alias); err != nil {
				t.Fatalf("alias %q fails ValidAlias: %v", c.Alias, err)
			}
			if kind == KindLocal && c.Machine != "" {
				t.Fatalf("local call got machine %q", c.Machine)
			}
			if c.Task == "" || c.Mode == "" {
				t.Fatalf("empty task or mode in %+v", c)
			}
			if c.Wait < 0 || c.Wait > MaxWait || c.MinRAM < 0 || c.MinDisk < 0 {
				t.Fatalf("out of range: %+v", c)
			}
		}
	})
}
