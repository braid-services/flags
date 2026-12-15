package flags_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"braid.services/actor"
	"braid.services/flags"
	"braid.services/leader"
	"braid.services/proc"
	"braid.services/proc/proctest"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

// A change made on one node is read on every other, and outlives the leader
// that took it.
func TestChangeReachesEveryNode(t *testing.T) {
	w := newWorld(t)
	a, b := start(w, "s1", checkout), start(w, "s2", checkout)
	if a.Get() != defaults() {
		t.Fatalf("before any change: %+v", a.Get())
	}

	d := w.mustChange("s1", set("price-timeout", duration(3*time.Second)), set("retry.max", integer(5)))
	if c := a.Get(); c.PriceTimeout != 3*time.Second || c.Retry.Max != 5 {
		t.Errorf("the node that made the change reads %+v once it is answered", c)
	}
	if d.GetVersion().GetNumber() != 1 || !d.GetFollowing() {
		t.Errorf("described as version %v, following %t", d.GetVersion(), d.GetFollowing())
	}
	eventually(t, "s2 reads the change", func() bool { return b.Get() == a.Get() })

	lead := w.leads()
	w.Kill(lead)
	eventually(t, "another voter takes a change", func() bool {
		_, err := w.change("s2", set("engine", str(Turbo)))
		return err == nil
	})
	eventually(t, "s1 reads it", func() bool { return a.Get().Engine == Turbo })
	if c := a.Get(); c.PriceTimeout != 3*time.Second {
		t.Errorf("the change the last leader took is lost: %+v", c)
	}

	// A node that comes later reads what is set by then.
	w.Restart(lead)
	w.vote(lead)
	if c := start(w, lead, checkout).Get(); c != a.Get() {
		t.Errorf("a node that came later reads %+v, not %+v", c, a.Get())
	}
}

// Local calls do not serialize replies. Neither Describe nor Change may
// hand out pointers into a snapshot, even on the authority's own node.
func TestLocalRepliesAreCopies(t *testing.T) {
	w := newWorld(t)
	node := w.leads()
	l := start(w, node, checkout)
	d := w.mustChange(node, set("engine", str(Turbo)))
	for _, reply := range []*flagsv1.Described{d, w.described(node)} {
		reply.Version.Number = 2
		flagOf(reply, "engine").Setting.Value = str(Classic)
		got := w.described(node)
		if got.GetVersion().GetNumber() != 1 || flagOf(got, "engine").GetSetting().GetValue().GetString_() != string(Turbo) {
			t.Fatalf("editing a reply changed the snapshot: %v", got)
		}
	}
	d = w.mustChange(node, set("new-pricing", boolean(true)))
	if got := l.Get(); !got.NewPricing || got.Engine != Turbo || d.GetVersion().GetNumber() != 2 {
		t.Errorf("the next change: %+v at %v", got, d.GetVersion())
	}
}

// The next leader goes on from the same origin, though nothing was ever set:
// two leaders at once, as may be for a moment, are never of two.
func TestOriginIsKept(t *testing.T) {
	w := newWorld(t)
	start(w, "s1", checkout)
	was := w.described("s1").GetVersion()
	if was.GetOrigin() == "" {
		t.Fatal("no origin")
	}
	w.Kill(w.leads())
	if is := start(w, "s2", checkout); is.Get() != defaults() {
		t.Errorf("read %+v", is.Get())
	}
	if is := w.described("s2").GetVersion(); !proto.Equal(is, was) {
		t.Errorf("the next leader is at %v, not %v", is, was)
	}
}

// With no authority, a node reads what it last did, and what it started with
// if it never heard from one.
func TestNoAuthority(t *testing.T) {
	w := newWorld(t)
	a := start(w, "s1", checkout)
	w.mustChange("s1", set("engine", str(Turbo)))
	for _, v := range w.cluster.Voters {
		w.Kill(v)
	}
	eventually(t, "s1 notices", func() bool { return !w.described("s1").GetFollowing() })
	if a.Get().Engine != Turbo {
		t.Error("the flags did not stay as they were")
	}

	b, err := checkout.Start(w.Node("s2"), w.cluster)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := b.Ready(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ready: %v", err)
	}
	if b.Get() != defaults() {
		t.Errorf("a node that never heard reads %+v", b.Get())
	}

	for _, v := range w.cluster.Voters {
		w.Restart(v)
		w.vote(v)
	}
	if err := b.Ready(soon(t)); err != nil {
		t.Fatal(err)
	}
	if b.Get().Engine != Turbo {
		t.Error("once the voters are back, what was set is not read")
	}
	eventually(t, "s1 follows again", func() bool { return w.described("s1").GetFollowing() })
}

// Voters that lost what they kept start anew, and nodes go with them,
// though they knew a later version.
func TestLostState(t *testing.T) {
	w := newWorld(t)
	a := start(w, "s1", checkout)
	seen := w.mustChange("s1", set("engine", str(Turbo))).GetVersion()
	w.mustChange("s1", set("retry.max", integer(1)))
	for _, v := range w.cluster.Voters {
		w.Kill(v)
	}
	for _, v := range w.cluster.Voters {
		w.stores[v] = leader.Memory()
		w.Restart(v)
		w.vote(v)
	}
	eventually(t, "the flags are as if never set", func() bool { return a.Get() == defaults() })
	w.mustChange("s1", set("retry.max", integer(2)))
	if a.Get().Retry.Max != 2 {
		t.Errorf("a change after that is not read: %+v", a.Get())
	}
	if _, err := agent("s1").Call[*flagsv1.Described](soon(t), w.Node("s1"),
		&flagsv1.Change{Edits: []*flagsv1.Edit{set("retry.max", nil)}, IfVersion: seen}); !errors.Is(err, flags.ErrChanged) {
		t.Errorf("a change for the first version of what was lost: %v", err)
	}
}

func (w *world) described(node string) *flagsv1.Described {
	w.t.Helper()
	d, err := proc.Named[*flagsv1.Describe](node, flags.ProcessName("checkout")).Call[*flagsv1.Described](soon(w.t), w.Node(node), &flagsv1.Describe{})
	if err != nil {
		w.t.Fatal(err)
	}
	return d
}

// A flag reads as its default while what it needs is off, keeps what it is
// set to meanwhile, and what it needs can always be turned off.
func TestNeeds(t *testing.T) {
	w := newWorld(t)
	l := start(w, "s1", checkout)
	d := w.mustChange("s1", set("loyalty", boolean(true)), set("loyalty-percent", float(20)))
	if c := l.Get(); c.Loyalty || c.Discount != 5 {
		t.Errorf("with its needs unmet, loyalty reads %+v", c)
	}
	f := flagOf(d, "loyalty")
	if got := strings.Join(f.GetHeldBy(), ","); got != "new-pricing,engine" || !f.GetSetting().GetValue().GetBool() || f.GetValue().GetBool() {
		t.Errorf("loyalty is described as %v", f)
	}
	if got := flagOf(d, "loyalty-percent").GetHeldBy(); len(got) != 1 || got[0] != "loyalty" {
		t.Errorf("loyalty-percent is held by %v", got)
	}
	if m, err := w.Node("s1").Inspect(soon(t), w.agentOf("s1")); err != nil || m["loyalty"] != "false, set to true but needs new-pricing and engine" {
		t.Errorf("inspected as %q, %v", m["loyalty"], err)
	}

	d = w.mustChange("s1", set("new-pricing", boolean(true)), set("engine", str(Turbo)))
	if c := l.Get(); !c.Loyalty || c.Discount != 20 {
		t.Errorf("with its needs met, loyalty reads %+v", c)
	}
	if got := flagOf(d, "loyalty").GetHeldBy(); len(got) > 0 {
		t.Errorf("loyalty is held by %v still", got)
	}
	w.mustChange("s1", set("new-pricing", boolean(false)))
	if c := l.Get(); c.Loyalty || c.Discount != 5 {
		t.Errorf("new-pricing is off, and loyalty reads %+v", c)
	}
}

func (w *world) agentOf(node string) proc.PID {
	pid, _ := w.Node(node).Whereis(flags.ProcessName("checkout"))
	return pid
}

func TestChangeRefused(t *testing.T) {
	w := newWorld(t)
	l := start(w, "s1", checkout)
	for want, edits := range map[string][]*flagsv1.Edit{
		"a change with no edits":                           nil,
		`checkout has no flag "nope"`:                      {set("nope", boolean(true))},
		"two edits of engine":                              {set("engine", str(Turbo)), set("engine", str(Classic))},
		"engine: takes a string, not a bool":               {set("engine", boolean(true))},
		"engine: fast is none of classic, turbo":           {set("engine", str("fast"))},
		"price-timeout: 1ms is not between 100ms and 10s":  {set("price-timeout", duration(time.Millisecond))},
		"retry.max: 256 does not fit a uint8":              {set("retry.max", integer(256))},
		"retry.max: -1 does not fit a uint8":               {set("retry.max", integer(-1))},
		errSlow.Error():                                    {set("retry.wait", duration(time.Second))},
		"for those with retry.wait 1s: " + errSlow.Error(): {set("retry.wait", nil, &flagsv1.Rule{Percent: 1, Value: duration(time.Second)})},
		"engine: rule 1: takes a string, not a nothing":    {set("engine", nil, &flagsv1.Rule{Percent: 1})},
		"engine: rule 1 is for nobody":                     {set("engine", nil, &flagsv1.Rule{Value: str(Turbo)})},
		"engine: rule 1: 101 is not a percentage":          {set("engine", nil, &flagsv1.Rule{Percent: 101, Value: str(Turbo)})},
		"engine: the rules' percentages add up to 120":     {set("engine", nil, &flagsv1.Rule{Percent: 60, Value: str(Turbo)}, &flagsv1.Rule{Percent: 60, Value: str(Classic)})},
		`engine: rule 2: the subject "bob" is named twice`: {set("engine", nil, &flagsv1.Rule{Subjects: []string{"bob"}, Value: str(Turbo)}, &flagsv1.Rule{Subjects: []string{"bob"}, Value: str(Classic)})},
		"engine: has 101 rules, over 100":                  {set("engine", nil, make([]*flagsv1.Rule, 101)...)},
	} {
		// One edit the set would take, beside: it must not be taken alone.
		if len(edits) > 0 {
			edits = append(edits, set("new-pricing", boolean(true)))
		}
		if _, err := w.change("s1", edits...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got the error %v, want one that says %s", err, want)
		}
	}
	if d := w.described("s1"); d.GetVersion().GetNumber() != 0 || l.Get() != defaults() {
		t.Errorf("changes refused were made: %+v", l.Get())
	}

	if _, err := proc.Named[*wrapperspb.BoolValue]("s1", flags.ProcessName("checkout")).Call[proto.Message](soon(t), w.Node("s1"), wrapperspb.Bool(true)); err == nil {
		t.Error("the process took a message that is not its own")
	}
	if _, err := checkout.Start(w.Node("s1"), w.cluster); !errors.Is(err, proc.ErrNameTaken) {
		t.Errorf("the set started twice on a node: %v", err)
	}
}

// Of two changes made for one version, one is refused; changes made for
// whichever version is the last are all made.
func TestChangesAtOnce(t *testing.T) {
	w := newWorld(t)
	start(w, "s1", checkout)
	l := start(w, "s2", checkout)
	seen := w.mustChange("s1", set("engine", str(Turbo))).GetVersion()
	for i, want := range []error{nil, flags.ErrChanged} {
		_, err := agent("s1").Call[*flagsv1.Described](soon(t), w.Node("s1"),
			&flagsv1.Change{Edits: []*flagsv1.Edit{set("engine", nil)}, IfVersion: seen})
		if !errors.Is(err, want) {
			t.Errorf("change %d for version 1: %v", i+1, err)
		}
	}

	names := []string{"new-pricing", "loyalty", "engine", "retry.max"}
	values := []*flagsv1.Value{boolean(true), boolean(true), str(Turbo), integer(7)}
	errs := make(chan error)
	for i, name := range names {
		go func() {
			_, err := w.change([]string{"s1", "s2"}[i%2], set(name, values[i]))
			errs <- err
		}()
	}
	for range names {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	eventually(t, "s2 reads all of them", func() bool {
		c := l.Get()
		return c.NewPricing && c.Loyalty && c.Engine == Turbo && c.Retry.Max == 7
	})
	if v := w.described("s2").GetVersion().GetNumber(); v != 6 {
		t.Errorf("six changes made version %d", v)
	}
}

// Who set a flag last, and why, is kept, when it was taken back too.
func TestWho(t *testing.T) {
	w := newWorld(t)
	start(w, "s1", checkout)
	before := time.Now()
	w.mustChange("s1", set("engine", str(Turbo)))
	d := w.mustChange("s1", set("engine", nil))
	s := flagOf(d, "engine").GetSetting()
	if s.GetBy() != "ann" || s.GetWhy() != "a test" || s.GetAt().AsTime().Before(before) || s.GetValue() != nil {
		t.Errorf("kept as %v", s)
	}
	if s := flagOf(d, "loyalty").GetSetting(); s != nil {
		t.Errorf("a flag nobody set is described as set: %v", s)
	}
}

// Two versions of a service run at once, as while it is deployed. Each reads
// what it can of what the other sets, and changes nothing else.
func TestTwoVersionsOfAService(t *testing.T) {
	type Newer struct {
		NewPricing   bool
		PriceTimeout int // in ms, where it was a duration
		Coupons      bool
	}
	newer := flags.Define("checkout", Newer{PriceTimeout: 2000}, nil)

	w := newWorld(t)
	older, next := start(w, "s1", checkout), start(w, "s2", newer)
	w.mustChange("s2", set("coupons", boolean(true)), set("new-pricing", boolean(true)), set("price-timeout", integer(50)))
	eventually(t, "the older reads what it can", func() bool { return older.Get().NewPricing })
	if got := older.Get().PriceTimeout; got != 2*time.Second {
		t.Errorf("the older reads an int as %v", got)
	}
	d := w.described("s1")
	if got := flagOf(d, "price-timeout").GetProblem(); got != "takes a duration, not a int" {
		t.Errorf("the problem is %q", got)
	}
	if got := d.GetUnknown(); len(got) != 1 || got[0] != "coupons" {
		t.Errorf("unknown to the older: %v", got)
	}
	if m, err := w.Node("s1").Inspect(soon(t), w.agentOf("s1")); err != nil || m["price-timeout"] != "2s, set wrong: takes a duration, not a int" {
		t.Errorf("inspected as %q, %v", m["price-timeout"], err)
	}

	w.mustChange("s1", set("engine", str(Turbo)))
	if c := older.Get(); c.Engine != Turbo {
		t.Errorf("the older reads %+v", c)
	}
	eventually(t, "the newer is at that version", func() bool { return w.described("s2").GetVersion().GetNumber() == 2 })
	if c := next.Get(); !c.Coupons || c.PriceTimeout != 50 {
		t.Errorf("the older's change took the newer's flags away: %+v", c)
	}
}

// Settings the service's own check refuses, as one of another version made
// them, leave the flags as they were.
func TestRefusedWhole(t *testing.T) {
	loose := flags.Define("checkout", defaults(), nil)
	log := &buffer{}
	w := newWorld(t, proctest.WithLogger(slog.New(slog.NewTextHandler(log, nil))))
	strict := start(w, "s1", checkout)
	start(w, "s2", loose)
	w.mustChange("s2", set("engine", str(Turbo)))
	eventually(t, "the first change", func() bool { return strict.Get().Engine == Turbo })
	w.mustChange("s2", set("retry.wait", duration(time.Hour)), set("engine", str(Classic)))
	eventually(t, "the second is refused", func() bool { return w.described("s1").GetProblem() == errSlow.Error() })
	if c := strict.Get(); c.Engine != Turbo || c.Retry.Wait != 100*time.Millisecond {
		t.Errorf("a part of it is read: %+v", c)
	}
	if m, err := w.Node("s1").Inspect(soon(t), w.agentOf("s1")); err != nil || m["(problem)"] != errSlow.Error() {
		t.Errorf("inspected as %v, %v", m, err)
	}
	// A node that starts now, as one newly deployed, is not ready: it would
	// run with the defaults as if nobody had set anything.
	if l, err := checkout.Start(w.Node("v1"), w.cluster); err != nil {
		t.Fatal(err)
	} else if err := l.Ready(soon(t)); !errors.Is(err, errSlow) {
		t.Errorf("ready: %v", err)
	}
	for _, want := range []string{"what is set is refused", errSlow.Error(), "level=WARN"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, log.String())
		}
	}
	w.mustChange("s2", set("retry.wait", nil))
	eventually(t, "the third is read", func() bool { return strict.Get().Engine == Classic })
}

// A check that panics refuses what it was given, and the node goes on.
func TestCheckPanics(t *testing.T) {
	odd := flags.Define("checkout", defaults(), func(s *flags.Schema[Config], _ *Config) {
		s.Check(func(c *Config) error { _ = 12 / c.Retry.Max; return nil })
	})
	w := newWorld(t)
	l := start(w, "s1", odd)
	start(w, "s2", flags.Define("checkout", defaults(), nil))
	if _, err := w.change("s1", set("retry.max", integer(0))); err == nil || !strings.Contains(err.Error(), "a check panicked: ") {
		t.Errorf("a change the check panics at: %v", err)
	}
	w.mustChange("s2", set("retry.max", integer(0)))
	eventually(t, "it is refused", func() bool { return strings.HasPrefix(w.described("s1").GetProblem(), "a check panicked: ") })
	if got := l.Get(); got != defaults() {
		t.Errorf("read %+v", got)
	}
	w.mustChange("s2", set("retry.max", integer(4)))
	eventually(t, "the next change is read", func() bool { return l.Get().Retry.Max == 4 })
}

func TestOnChange(t *testing.T) {
	w := newWorld(t)
	l := start(w, "s1", checkout)
	var told atomic.Value
	told.Store("")
	l.OnChange(func(old, new Config) { told.Store(fmt.Sprintf("%s%s>%s ", told.Load(), old.Engine, new.Engine)) })
	w.mustChange("s1", set("engine", str(Turbo)))
	w.mustChange("s1", set("engine", str(Turbo), &flagsv1.Rule{Percent: 10, Value: str(Classic)}))
	w.mustChange("s1", set("engine", nil))
	if got := told.Load(); got != "classic>turbo turbo>classic " {
		t.Errorf("told of %q", got)
	}
}

func TestOnChangeCanRegister(t *testing.T) {
	w := newWorld(t)
	l := start(w, "s1", checkout)
	var calls atomic.Int32
	l.OnChange(func(_, _ Config) {
		l.OnChange(func(_, _ Config) { calls.Add(1) })
	})
	w.mustChange("s1", set("engine", str(Turbo)))
	w.mustChange("s1", set("engine", str(Classic)))
	if got := calls.Load(); got != 1 {
		t.Errorf("new callback ran %d times, want once on the next change", got)
	}
}

// reader answers with the engine it reads for whoever a call is about.
type reader struct {
	actor.CallsOnly[*wrapperspb.BoolValue]
	conf *flags.Live[Config]
}

func (r *reader) HandleCall(ctx context.Context, _ *wrapperspb.BoolValue) (proto.Message, error) {
	return wrapperspb.String(flags.Subject(ctx) + " " + string(r.conf.For(ctx).Engine)), nil
}

// passer calls next, saying nothing of whom the call is about.
type passer struct {
	actor.CallsOnly[*wrapperspb.BoolValue]
	next proc.Addr[*wrapperspb.BoolValue]
}

func (p *passer) HandleCall(ctx context.Context, m *wrapperspb.BoolValue) (proto.Message, error) {
	return p.next.Call[*wrapperspb.StringValue](ctx, proc.Self(ctx), m)
}

// The subject named where a request comes in is whom the flags are read for
// two nodes further on.
func TestSubjectGoesWithTheRequest(t *testing.T) {
	w := newWorld(t)
	l := start(w, "s2", checkout)
	start(w, "s1", checkout)
	w.mustChange("s2", set("engine", nil, &flagsv1.Rule{Subjects: []string{"bob"}, Value: str(Turbo)}))
	end, err := w.Node("s2").Spawn(actor.Run(&reader{conf: l}), proc.WithName("reader"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Node("s1").Spawn(actor.Run(&passer{next: end}), proc.WithName("passer")); err != nil {
		t.Fatal(err)
	}
	first := proc.Named[*wrapperspb.BoolValue]("s1", "passer")
	for who, want := range map[string]string{"bob": "bob turbo", "eve": "eve classic", "": " classic"} {
		got, err := first.Call[*wrapperspb.StringValue](flags.WithSubject(soon(t), who), w.Node("v1"), wrapperspb.Bool(true))
		if err != nil || got.GetValue() != want {
			t.Errorf("for %q: %q, %v", who, got.GetValue(), err)
		}
	}
}
