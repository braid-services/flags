// Shows and changes flags through a node's Inspector, as a console would.
// The node must allow it to ask for flags and to change them, as
// example/shop does (inspect.AllowQueries, inspect.AllowCalls). It knows
// nothing of the services whose flags they are: each set describes itself.
//
//	flagctl                                       every flag of the node
//	flagctl set payment-timeout=2s                for everyone, whatever was set for some
//	flagctl set -percent 10 billing=billing-2     for a tenth of the subjects
//	flagctl set -for ann,bob new-pricing=true     for these two as well
//	flagctl reset billing payment-timeout         back to the default, for everyone
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"braid.services/flags"
	flagsv1 "braid.services/flags/proto/braid/flags/v1"
	inspectv1 "braid.services/inspect/proto/braid/inspect/v1"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("flagctl: ")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err := run(ctx, os.Args[1:])
	cancel()
	if s, ok := status.FromError(err); ok && err != nil {
		log.Fatal(s.Message())
	} else if err != nil {
		log.Fatal(err)
	}
}

// command is what the arguments ask for.
type command struct {
	addr, of string
	name     string // list, set or reset
	flags    []string
	by, why  string
	rule     *flagsv1.Rule // whom a set is for, without its value; nil for everyone
}

func parse(args []string) (command, error) {
	c := command{}
	fs := flag.NewFlagSet("flagctl", flag.ContinueOnError)
	fs.StringVar(&c.addr, "inspector", "127.0.0.1:7070", "the address of the node's Inspector")
	fs.StringVar(&c.of, "set", "", "the service whose flags to change, if the node runs several")
	fs.StringVar(&c.by, "by", os.Getenv("USER"), "who changes them")
	fs.StringVar(&c.why, "why", "", "why")
	percent := fs.Float64("percent", 0, "change them for this share of the subjects only")
	subjects := fs.String("for", "", "change them for these subjects only, separated by commas")

	// Options may stand before, between and after the words.
	var words []string
	for {
		if err := fs.Parse(args); err != nil {
			return c, err
		}
		if fs.NArg() == 0 {
			break
		}
		words, args = append(words, fs.Arg(0)), fs.Args()[1:]
	}
	var hasPercent, hasSubjects bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "percent":
			hasPercent = true
		case "for":
			hasSubjects = true
		}
	})
	if hasPercent || hasSubjects {
		c.rule = &flagsv1.Rule{Percent: *percent}
		if hasSubjects {
			c.rule.Subjects = strings.Split(*subjects, ",")
		}
	}

	if c.name = "list"; len(words) > 0 {
		c.name, c.flags = words[0], words[1:]
	}
	switch {
	case !slices.Contains([]string{"list", "set", "reset"}, c.name):
		return c, fmt.Errorf("%s is not a command: list, set or reset", c.name)
	case c.name == "list" && (len(c.flags) > 0 || c.rule != nil):
		return c, errors.New("list takes no flags, and is for no one in particular")
	case c.name != "list" && len(c.flags) == 0:
		return c, fmt.Errorf("%s needs a flag", c.name)
	case c.name == "reset" && c.rule != nil:
		return c, errors.New("reset is for everyone: it takes no -for and no -percent")
	case hasPercent && !(*percent > 0 && *percent <= 100), hasSubjects && *subjects == "":
		return c, errors.New("-percent takes more than 0 and 100 at most, and -for a subject: reset takes a flag back")
	}
	return c, nil
}

func run(ctx context.Context, args []string) error {
	cmd, err := parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(cmd.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	c := client{inspectv1.NewInspectorClient(conn)}
	sets, err := c.sets(ctx)
	if err != nil {
		return err
	}
	if cmd.name == "list" {
		for _, d := range sets {
			show(d)
		}
		return nil
	}
	i := slices.IndexFunc(sets, func(d *flagsv1.Described) bool { return d.GetSet() == cmd.of || cmd.of == "" && len(sets) == 1 })
	if i < 0 {
		return errors.New("say which of the node's sets with -set")
	}
	change, err := cmd.change(sets[i])
	if err != nil {
		return err
	}
	got, err := c.change(ctx, flags.ProcessName(sets[i].GetSet()), change)
	if err != nil {
		return err
	}
	show(got)
	return nil
}

// change is what the command makes of d.
func (cmd command) change(d *flagsv1.Described) (*flagsv1.Change, error) {
	if d.GetVersion() == nil {
		return nil, fmt.Errorf("%s has not heard from the authority yet; try again", d.GetSet())
	}
	change := &flagsv1.Change{By: cmd.by, Why: cmd.why, IfVersion: d.GetVersion()}
	for _, arg := range cmd.flags {
		name, value, given := strings.Cut(arg, "=")
		if given != (cmd.name == "set") {
			return nil, fmt.Errorf("%s: set takes flag=value, and reset a flag alone", arg)
		}
		i := slices.IndexFunc(d.GetFlags(), func(f *flagsv1.Flag) bool { return f.GetName() == name })
		if i < 0 {
			return nil, fmt.Errorf("%s has no flag %s", d.GetSet(), name)
		}
		e, f := &flagsv1.Edit{Flag: name}, d.GetFlags()[i]
		if given {
			v, err := read(value, f.GetDefault())
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			if cmd.rule == nil {
				e.Value = v
			} else {
				e.Value, e.Rules = f.GetSetting().GetValue(), with(f.GetSetting().GetRules(), cmd.rule, v)
			}
		}
		change.Edits = append(change.Edits, e)
	}
	return change, nil
}

// with is rules once those whom the rule to is for have the value v. The
// subjects it names leave the rules they were in. A percentage replaces the
// one v had.
func with(rules []*flagsv1.Rule, to *flagsv1.Rule, v *flagsv1.Value) []*flagsv1.Rule {
	var next []*flagsv1.Rule
	var of *flagsv1.Rule // v's
	for _, r := range rules {
		r = proto.CloneOf(r)
		r.Subjects = slices.DeleteFunc(r.Subjects, func(s string) bool { return slices.Contains(to.GetSubjects(), s) })
		if of == nil && proto.Equal(r.GetValue(), v) {
			of = r
		}
		next = append(next, r)
	}
	if of == nil {
		of = &flagsv1.Rule{Value: v}
		next = append(next, of)
	}
	of.Subjects = append(of.Subjects, to.GetSubjects()...)
	if to.GetPercent() > 0 {
		of.Percent = to.GetPercent()
	}
	return slices.DeleteFunc(next, func(r *flagsv1.Rule) bool { return len(r.GetSubjects()) == 0 && r.GetPercent() == 0 })
}

type client struct{ inspectv1.InspectorClient }

// describe asks the process of the node called name for its set. A query
// leaves no trace on the node, however often a page asks.
func (c client) describe(ctx context.Context, name string) (*flagsv1.Described, error) {
	body, err := anypb.New(&flagsv1.Describe{})
	if err != nil {
		return nil, err
	}
	resp, err := c.Query(ctx, &inspectv1.QueryRequest{Target: named(name), Body: body})
	if err != nil {
		return nil, err
	}
	d := &flagsv1.Described{}
	return d, resp.GetBody().UnmarshalTo(d)
}

// change has the process of the node called name change its set. The node
// logs a call, with who made it.
func (c client) change(ctx context.Context, name string, change *flagsv1.Change) (*flagsv1.Described, error) {
	body, err := anypb.New(change)
	if err != nil {
		return nil, err
	}
	resp, err := c.Call(ctx, &inspectv1.CallRequest{Target: named(name), Body: body})
	if err != nil {
		return nil, err
	}
	d := &flagsv1.Described{}
	return d, resp.GetBody().UnmarshalTo(d)
}

func named(name string) *inspectv1.Target {
	return &inspectv1.Target{Kind: &inspectv1.Target_Name{Name: name}}
}

// sets is the sets the node runs.
func (c client) sets(ctx context.Context) ([]*flagsv1.Described, error) {
	list, err := c.ListProcesses(ctx, &inspectv1.ListProcessesRequest{Label: flags.ProcessLabel})
	if err != nil {
		return nil, err
	}
	var sets []*flagsv1.Described
	for {
		page, err := list.Recv()
		if errors.Is(err, io.EOF) {
			return sets, nil
		}
		if err != nil {
			return nil, err
		}
		for _, p := range page.GetProcesses() {
			d, err := c.describe(ctx, p.GetName())
			if err != nil {
				return nil, err
			}
			sets = append(sets, d)
		}
	}
}

// read reads s as a value of the kind like is.
func read(s string, like *flagsv1.Value) (*flagsv1.Value, error) {
	switch like.GetKind().(type) {
	case *flagsv1.Value_Bool:
		b, err := strconv.ParseBool(s)
		return &flagsv1.Value{Kind: &flagsv1.Value_Bool{Bool: b}}, err
	case *flagsv1.Value_Int:
		i, err := strconv.ParseInt(s, 10, 64)
		return &flagsv1.Value{Kind: &flagsv1.Value_Int{Int: i}}, err
	case *flagsv1.Value_Float:
		f, err := strconv.ParseFloat(s, 64)
		return &flagsv1.Value{Kind: &flagsv1.Value_Float{Float: f}}, err
	case *flagsv1.Value_Duration:
		d, err := time.ParseDuration(s)
		return &flagsv1.Value{Kind: &flagsv1.Value_Duration{Duration: durationpb.New(d)}}, err
	default:
		return &flagsv1.Value{Kind: &flagsv1.Value_String_{String_: s}}, nil
	}
}

func text(v *flagsv1.Value) string {
	switch k := v.GetKind().(type) {
	case *flagsv1.Value_Bool:
		return strconv.FormatBool(k.Bool)
	case *flagsv1.Value_Int:
		return strconv.FormatInt(k.Int, 10)
	case *flagsv1.Value_Float:
		return strconv.FormatFloat(k.Float, 'g', -1, 64)
	case *flagsv1.Value_Duration:
		return k.Duration.AsDuration().String()
	default:
		return v.GetString_()
	}
}

// show prints a set: what the node reads, and what there is to say of it.
func show(d *flagsv1.Described) {
	fmt.Printf("%s, version %d", d.GetSet(), d.GetVersion().GetNumber())
	if !d.GetFollowing() {
		fmt.Print(", as last heard from the authority")
	}
	fmt.Println()
	if p := d.GetProblem(); p != "" {
		fmt.Println("refused as a whole:", p)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, f := range d.GetFlags() {
		_, _ = fmt.Fprintf(w, "  %s\t%s\t%s\n", f.GetName(), text(f.GetValue()), strings.Join(notes(f), "; "))
	}
	_ = w.Flush()
}

func notes(f *flagsv1.Flag) []string {
	var notes []string
	s := f.GetSetting()
	for _, r := range s.GetRules() {
		var who []string
		if len(r.GetSubjects()) > 0 {
			who = append(who, strings.Join(r.GetSubjects(), ", "))
		}
		if r.GetPercent() > 0 {
			who = append(who, strconv.FormatFloat(r.GetPercent(), 'g', -1, 64)+"%")
		}
		notes = append(notes, text(r.GetValue())+" for "+strings.Join(who, " and "))
	}
	if len(f.GetHeldBy()) > 0 {
		note := "needs " + strings.Join(f.GetHeldBy(), " and ")
		if s.GetValue() != nil && !proto.Equal(s.GetValue(), f.GetValue()) {
			note = "set to " + text(s.GetValue()) + " but " + note
		}
		notes = append(notes, note)
	}
	if f.GetProblem() != "" {
		notes = append(notes, "set wrong: "+f.GetProblem())
	}
	if s != nil {
		note := "by " + cmp.Or(s.GetBy(), "nobody who said")
		if s.GetCaller() != "" {
			note += " from " + s.GetCaller()
		}
		note += " at " + s.GetAt().AsTime().Local().Format(time.TimeOnly)
		if s.GetWhy() != "" {
			note += ": " + s.GetWhy()
		}
		notes = append(notes, note)
	}
	return append(notes, f.GetHelp())
}
