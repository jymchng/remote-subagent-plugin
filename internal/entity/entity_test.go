package entity

import "testing"

func TestMakeIDAndSplit(t *testing.T) {
	id, err := MakeID("gpu1", "ab12cd34")
	if err != nil || id != "gpu1/ab12cd34" {
		t.Fatalf("%v %v", id, err)
	}
	m, s, ok := id.Split()
	if !ok || m != "gpu1" || s != "ab12cd34" {
		t.Fatal("split")
	}
	for _, bad := range [][2]string{{"", "ab12cd34"}, {"G1", "ab12cd34"}, {"a/b", "ab12cd34"}, {"m", "AB12CD34"}, {"m", "ab12cd3"}, {"m", "zz12cd34"}} {
		if _, err := MakeID(bad[0], bad[1]); err == nil {
			t.Errorf("MakeID%v should fail", bad)
		}
	}
	if _, _, ok := ID("nope").Split(); ok {
		t.Fatal("bad id split")
	}
	if id.FileSafe() != "gpu1-ab12cd34" {
		t.Fatal(id.FileSafe())
	}
}

func TestValidAlias(t *testing.T) {
	for _, ok := range []string{"builder", "a", "b-1_x", "0abc"} {
		if ValidAlias(ok) != nil {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "Builder", "-x", "has space", "a/b", "../x", "rsap", "all", "x.sock", "a@b", "[REMOTE]x",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"} {
		if ValidAlias(bad) == nil {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

func TestStripLabel(t *testing.T) {
	cases := map[string]string{
		"[REMOTE] builder":     "builder",
		"[remote] [LOCAL]  x":  "x",
		"  plain ":             "plain",
		"[REMOTE]":             "",
		"name [REMOTE] inside": "name [REMOTE] inside",
	}
	for in, want := range cases {
		if got := StripLabel(in); got != want {
			t.Errorf("StripLabel(%q)=%q want %q", in, got, want)
		}
	}
	if DisplayName(LabelRemote, "b") != "[REMOTE] b" || DisplayName(LabelNone, "b") != "b" {
		t.Fatal("DisplayName")
	}
}

func TestGroupRecord(t *testing.T) {
	e := GroupRecord("m1/00000001", "m1", "body")
	if b, ok := e.GroupBody(); !ok || b != "body" || e.MovedTo() == "" {
		t.Errorf("%+v", e)
	}
	for _, x := range []Entity{{Name: "x"}, {ID: "m1/00000001"}, {Name: e.Name, SessionID: "s"}, {Name: e.Name, Label: LabelLocal}, Entity{ID: "m1/00000002"}.Moved("m2/00000001")} {
		if _, ok := x.GroupBody(); ok {
			t.Errorf("%+v is taken for a group record", x)
		}
	}
}
