package main

import (
	"strings"
	"testing"
)

const sample = `,base.txt,,head.txt,,,
,sec/op,CI,sec/op,CI,vs base,P
FrameEncode-4,4.0e-07,1%,4.9e-07,2%,+22.50%,p=0.002 n=8
FrameDecode-4,8.0e-07,1%,8.4e-07,9%,~,p=0.3 n=8
ShardIndex-4,9.0e-08,1%,9.5e-08,1%,+5.56%,p=0.002 n=8
Tiny-4,7.0e-09,1%,1.25e-08,1%,+78.57%,p=0.002 n=8
Edge-4,1.5e-08,1%,2.5e-08,1%,+66.67%,p=0.002 n=8
OnlyBase-4,1e-06,1%,,,,
geomean,1,,1,,+1%,

,base.txt,,head.txt,,,
,allocs/op,CI,allocs/op,CI,vs base,P
FrameEncode-4,0,0%,0,0%,~,p=1.000 n=8
FrameDecode-4,1,0%,2,0%,+100.00%,p=0.000 n=8
ShardIndex-4,0,0%,1,0%,?,p=0.000 n=8
geomean,1,,1,,+1%,
`

func TestBenchGate(t *testing.T) {
	bad, checked, err := benchGate(strings.NewReader(sample), 10)
	if err != nil {
		t.Fatal(err)
	}
	if checked != 8 {
		t.Fatalf("checked %d, want 8", checked)
	}
	var got []string
	for _, b := range bad {
		got = append(got, b.Name+" "+b.Unit)
	}
	// Tiny-4 is under the alignment floor on both sides; Edge-4 crosses it and is judged.
	want := "FrameEncode-4 sec/op|Edge-4 sec/op|FrameDecode-4 allocs/op|ShardIndex-4 allocs/op"
	if strings.Join(got, "|") != want {
		t.Fatalf("findings %q, want %q", strings.Join(got, "|"), want)
	}
	if bad, _, _ := benchGate(strings.NewReader(sample), 30); len(bad) != 3 {
		t.Fatalf("threshold 30: %d findings, want Edge-4 and the 2 alloc ones", len(bad))
	}
}
