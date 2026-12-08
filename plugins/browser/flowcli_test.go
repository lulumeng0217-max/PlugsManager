package main

import (
	"flag"
	"testing"
)

func TestParseFlagsAndArgsAllowsMixedOrder(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	var vars kvFlag
	fs.Var(&vars, "var", "k=v")

	pos, err := parseFlagsAndArgs(fs, []string{"demo", "--var", "a=1", "extra", "--var", "b=2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pos) != 2 || pos[0] != "demo" || pos[1] != "extra" {
		t.Fatalf("positional = %#v", pos)
	}
	got, err := vars.values()
	if err != nil {
		t.Fatalf("values: %v", err)
	}
	if got["a"] != "1" || got["b"] != "2" {
		t.Fatalf("vars = %#v", got)
	}
}

func TestKVFlagRejectsMalformed(t *testing.T) {
	var v kvFlag
	if err := v.Set("novalue"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if _, err := v.values(); err == nil {
		t.Fatal("缺少 = 应当报错")
	}
}
