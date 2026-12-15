package main

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

func str(s string) *flagsv1.Value {
	return &flagsv1.Value{Kind: &flagsv1.Value_String_{String_: s}}
}

// made is what a command line makes of a node whose billing is b1, but b2
// for ann and bob and a tenth of the others.
func made(t *testing.T, line string) (*flagsv1.Edit, error) {
	t.Helper()
	d := &flagsv1.Described{Set: "checkout", Version: &flagsv1.Version{Origin: "current"}, Flags: []*flagsv1.Flag{{
		Name: "billing", Default: str("b1"),
		Setting: &flagsv1.Setting{Value: str("b3"), Rules: []*flagsv1.Rule{{Subjects: []string{"ann", "bob"}, Percent: 10, Value: str("b2")}}},
	}}}
	cmd, err := parse(strings.Fields(line))
	if err != nil {
		return nil, err
	}
	c, err := cmd.change(d)
	if err != nil {
		return nil, err
	}
	return c.GetEdits()[0], nil
}

func TestChangeNeedsVersion(t *testing.T) {
	cmd, err := parse([]string{"set", "-for", "ann", "billing=b2"})
	if err != nil {
		t.Fatal(err)
	}
	d := &flagsv1.Described{Set: "checkout", Flags: []*flagsv1.Flag{{Name: "billing", Default: str("b1")}}}
	if _, err := cmd.change(d); err == nil {
		t.Error("made an unconditional change before the first sync")
	}
	d.Version = &flagsv1.Version{Origin: "current"}
	if c, err := cmd.change(d); err != nil || !proto.Equal(c.GetIfVersion(), d.Version) {
		t.Errorf("version zero: change %v, error %v", c, err)
	}
}

func TestCommands(t *testing.T) {
	rule := func(v string, percent float64, subjects ...string) *flagsv1.Rule {
		return &flagsv1.Rule{Value: str(v), Percent: percent, Subjects: subjects}
	}
	for line, want := range map[string]*flagsv1.Edit{
		"set billing=b2":                     {Value: str("b2")},
		"-why x set billing=b2":              {Value: str("b2")},
		"set billing=b2 -percent 50":         {Value: str("b3"), Rules: []*flagsv1.Rule{rule("b2", 50, "ann", "bob")}},
		"set -percent 20 billing=b1":         {Value: str("b3"), Rules: []*flagsv1.Rule{rule("b2", 10, "ann", "bob"), rule("b1", 20)}},
		"set -for eve,bob billing=b1":        {Value: str("b3"), Rules: []*flagsv1.Rule{rule("b2", 10, "ann"), rule("b1", 0, "eve", "bob")}},
		"set -for eve -percent 5 billing=b2": {Value: str("b3"), Rules: []*flagsv1.Rule{rule("b2", 5, "ann", "bob", "eve")}},
		"reset billing":                      {},
	} {
		want.Flag = "billing"
		if got, err := made(t, line); err != nil || !proto.Equal(got, want) {
			t.Errorf("%s: %v, %v", line, got, err)
		}
	}
	for line, want := range map[string]string{
		"set -percent 0 billing=b2":            "-percent takes more than 0",
		"set -percent -5 billing=b2":           "-percent takes more than 0",
		"set -percent NaN billing=b2":          "-percent takes more than 0",
		"set -for= billing=b2":                 "-percent takes more than 0",
		"set -for eve -percent -5 billing=b2":  "-percent takes more than 0",
		"set -for eve -percent NaN billing=b2": "-percent takes more than 0",
		"set -for eve -percent 0 billing=b2":   "-percent takes more than 0",
		"reset -for ann billing":               "reset is for everyone",
		"reset billing=b1":                     "reset a flag alone",
		"set billing":                          "set takes flag=value",
		"set nope=1":                           "no flag nope",
		"set":                                  "needs a flag",
		"list billing":                         "list takes no flags",
		"-percent 5":                           "list takes no flags",
		"billing=b2":                           "not a command",
	} {
		if _, err := made(t, line); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: the error %v, not one that says %q", line, err, want)
		}
	}
}
