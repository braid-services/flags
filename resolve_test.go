package flags

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

type colours struct {
	Paint bool
	Wall  string
	Door  string
}

var errClash = errors.New("a wall and a door of one colour")

var palette = Define("palette", colours{Wall: "white", Door: "brown"}, func(s *Schema[colours], c *colours) {
	s.Needs(&c.Wall, On(&c.Paint))
	s.Check(func(c *colours) error {
		if c.Wall == c.Door {
			return errClash
		}
		return nil
	})
})

func wstr(s string) *flagsv1.Value { return &flagsv1.Value{Kind: &flagsv1.Value_String_{String_: s}} }
func wbool(b bool) *flagsv1.Value  { return &flagsv1.Value{Kind: &flagsv1.Value_Bool{Bool: b}} }

func settings(flags map[string]*flagsv1.Setting) *flagsv1.Settings {
	return &flagsv1.Settings{Version: &flagsv1.Version{Origin: "o", Number: 1}, Flags: flags}
}

func rules(rs ...*flagsv1.Rule) *flagsv1.Setting { return &flagsv1.Setting{Rules: rs} }

// A share is as large as it says, the same each time, only grows when it is
// raised, and is drawn anew for each flag.
func TestShares(t *testing.T) {
	const people = 100_000
	at := func(flag string, percent float64) map[string]bool {
		r, err := palette.rules(&field{name: flag, typ: palette.fields[1].typ}, []*flagsv1.Rule{{Percent: percent, Value: wstr("x")}})
		if err != nil {
			t.Fatal(err)
		}
		in := map[string]bool{}
		for i := range people {
			if who := fmt.Sprintf("user-%d", i); r.rule(who) == 1 {
				in[who] = true
			}
		}
		return in
	}
	five, twenty, other := at("wall", 5), at("wall", 20), at("door", 5)
	for name, s := range map[string]struct {
		got  int
		want float64
	}{"5%": {len(five), 5000}, "20%": {len(twenty), 20000}, "another flag's 5%": {len(other), 5000}} {
		if math.Abs(float64(s.got)-s.want) > 5*math.Sqrt(s.want) {
			t.Errorf("%s of %d people are %d", name, people, s.got)
		}
	}
	both := 0
	for who := range five {
		if !twenty[who] {
			t.Fatalf("%s is in at 5%% and out at 20%%", who)
		}
		if other[who] {
			both++
		}
	}
	if math.Abs(float64(both)-250) > 100 {
		t.Errorf("%d of one flag's 5%% are in another's, not near 250", both)
	}
	if n := len(at("wall", 100)); n != people {
		t.Errorf("100%% are %d of %d", n, people)
	}
}

// Nodes of any version of this package draw the same shares.
func TestPercentileNeverChanges(t *testing.T) {
	for who, want := range map[string]float64{"user-1": 86.86937837176055, "user-2": 96.63016125039563, "": 33.96822456354786} {
		if got := percentile(seedOf("checkout", "engine"), who); got != want {
			t.Errorf("%q is at %v, not %v", who, got, want)
		}
	}
}

// Rules share out the subjects: each has its own, and those a rule names
// have its value whatever share they are in.
func TestRules(t *testing.T) {
	n := palette.resolve(settings(map[string]*flagsv1.Setting{
		"paint": {Value: wbool(true)},
		"door": rules(
			&flagsv1.Rule{Percent: 30, Value: wstr("red")},
			&flagsv1.Rule{Percent: 30, Value: wstr("blue"), Subjects: []string{"ann", "bob", "cat", "dan", "eve"}}),
	}), palette.unset())
	for _, who := range []string{"ann", "bob", "cat", "dan", "eve"} {
		if got := n.of(who).Door; got != "blue" {
			t.Errorf("%s has a %s door", who, got)
		}
	}
	count := map[string]int{}
	for i := range 10_000 {
		count[n.of(fmt.Sprint(i)).Door]++
	}
	for colour, want := range map[string]float64{"red": 3000, "blue": 3000, "brown": 4000} {
		if math.Abs(float64(count[colour])-want) > 5*math.Sqrt(want) {
			t.Errorf("%d doors are %s, not near %v", count[colour], colour, want)
		}
	}
	if got := n.of("").Door; got != "brown" {
		t.Errorf("for no one the door is %s", got)
	}
}

// What a rule gives is subject to Needs, for the one it gives it to.
func TestRulesAndNeeds(t *testing.T) {
	n := palette.resolve(settings(map[string]*flagsv1.Setting{
		"paint": rules(&flagsv1.Rule{Subjects: []string{"ann"}, Value: wbool(true)}),
		"wall":  {Value: wstr("green")},
	}), palette.unset())
	for who, want := range map[string]string{"ann": "green", "bob": "white", "": "white"} {
		if got := n.of(who).Wall; got != want {
			t.Errorf("for %q the wall is %s, not %s", who, got, want)
		}
	}
}

// What a flag needs may be declared after it, and need others itself.
func TestNeedsInAnyOrder(t *testing.T) {
	type chain struct{ A, B, C bool }
	set := Define("chain", chain{}, func(s *Schema[chain], c *chain) {
		s.Needs(&c.A, On(&c.B))
		s.Needs(&c.B, On(&c.C))
	})
	if got := set.held(chain{A: true, B: true}); got != (chain{}) {
		t.Errorf("without c: %+v", got)
	}
	if want := (chain{A: true, B: true, C: true}); set.held(want) != want {
		t.Errorf("with all: %+v", set.held(want))
	}
}

// Settings that come late are not taken in place of newer ones.
func TestOlderSettings(t *testing.T) {
	l := palette.live(palette.unset())
	at := func(origin string, number uint64, door string) *flagsv1.Settings {
		return &flagsv1.Settings{
			Version: &flagsv1.Version{Origin: origin, Number: number},
			Flags:   map[string]*flagsv1.Setting{"door": {Value: wstr(door)}},
		}
	}
	for _, s := range []struct {
		settings *flagsv1.Settings
		want     string
	}{
		{at("x", 2, "red"), "red"},
		{at("x", 1, "blue"), "red"},
		{at("x", 2, "blue"), "red"},
		{at("x", 3, "blue"), "blue"},
		{at("y", 1, "green"), "green"}, // the voters lost the other
	} {
		l.take(s.settings, l.now.Load(), slog.New(slog.DiscardHandler))
		if got := l.Get().Door; got != s.want {
			t.Errorf("after %v the door is %s, not %s", s.settings, got, s.want)
		}
	}
}

// A push, or a reply to an earlier request, cannot undo an origin change.
func TestLateSettingsAfterReset(t *testing.T) {
	l := palette.live(palette.unset())
	log := slog.New(slog.DiscardHandler)
	old := settings(map[string]*flagsv1.Setting{"door": {Value: wstr("red")}})
	l.take(old, l.now.Load(), log)
	before := l.now.Load()
	reset := &flagsv1.Settings{Version: &flagsv1.Version{Origin: "new"}}
	if l.take(reset, nil, log) || l.Get().Door != "red" {
		t.Fatal("a push switched origins without asking")
	}
	if !l.take(reset, before, log) || l.Get().Door != "brown" {
		t.Fatal("an answer did not switch origins")
	}
	if l.take(old, nil, log) || l.take(old, before, log) || l.Get().Door != "brown" {
		t.Fatal("old settings restored a lost history")
	}
}

func TestInvalidSettingDefaultsWholeFlag(t *testing.T) {
	for name, setting := range map[string]*flagsv1.Setting{
		"rule":  {Value: wstr("red"), Rules: []*flagsv1.Rule{{Subjects: []string{"ann"}, Value: wbool(true)}}},
		"value": {Value: wbool(true), Rules: []*flagsv1.Rule{{Subjects: []string{"ann"}, Value: wstr("red")}}},
	} {
		n := palette.resolve(settings(map[string]*flagsv1.Setting{
			"paint": {Value: wbool(true)}, "door": setting,
		}), palette.unset())
		if n.trouble([]string{"door"}) == nil {
			t.Errorf("accepted a change with an invalid %s", name)
		}
		for _, who := range []string{"", "ann"} {
			if got := n.of(who); got.Door != "brown" || !got.Paint {
				t.Errorf("invalid %s, subject %q: %+v", name, who, got)
			}
		}
	}
}

func TestDurationLimits(t *testing.T) {
	type config struct{ Timeout time.Duration }
	set := Define("timeouts", config{}, func(s *Schema[config], c *config) {
		s.Between(&c.Timeout, math.MinInt64, math.MaxInt64)
	})
	for _, d := range []time.Duration{math.MinInt64, math.MaxInt64} {
		pb := durationpb.New(d)
		w := &flagsv1.Value{Kind: &flagsv1.Value_Duration{Duration: pb}}
		if got, err := set.fields[0].read(w); err != nil || got.Int() != int64(d) {
			t.Errorf("%v decoded as %v, %v", d, got, err)
		}
		if d < 0 {
			pb.Nanos--
		} else {
			pb.Nanos++
		}
		if _, err := set.fields[0].read(w); err == nil {
			t.Errorf("accepted %v outside the duration range", pb)
		}
	}
}

// A change is refused if the checks refuse it for someone, and only then.
// Were it made all the same, by a program with other checks, that someone
// would have the values that are for no one in particular.
func TestRulesThatClash(t *testing.T) {
	red, brown := wstr("red"), wstr("brown")
	for name, tt := range map[string]struct {
		wall, door []*flagsv1.Rule
		want       string // the refusal
		ann        colours
	}{
		"two people": {
			wall: []*flagsv1.Rule{{Subjects: []string{"ann"}, Value: red}},
			door: []*flagsv1.Rule{{Subjects: []string{"bob"}, Value: red}},
			ann:  colours{Paint: true, Wall: "red", Door: "brown"},
		},
		"one person": {
			wall: []*flagsv1.Rule{{Subjects: []string{"ann"}, Value: red}},
			door: []*flagsv1.Rule{{Subjects: []string{"ann"}, Value: red}},
			want: "for those with wall red and door red: " + errClash.Error(),
			ann:  colours{Paint: true, Wall: "white", Door: "brown"},
		},
		"right only together": {
			wall: []*flagsv1.Rule{{Subjects: []string{"ann"}, Value: brown}},
			door: []*flagsv1.Rule{{Subjects: []string{"ann"}, Value: red}},
			ann:  colours{Paint: true, Wall: "brown", Door: "red"},
		},
		"a person and a share": {
			wall: []*flagsv1.Rule{{Subjects: []string{"ann"}, Value: red}},
			door: []*flagsv1.Rule{{Percent: 100, Value: red}},
			want: "for those with wall red and door red: " + errClash.Error(),
			ann:  colours{Paint: true, Wall: "white", Door: "brown"},
		},
		"two shares": {
			wall: []*flagsv1.Rule{{Percent: 1, Value: red}},
			door: []*flagsv1.Rule{{Percent: 1, Value: red}},
			want: "for those with wall red and door red: " + errClash.Error(),
			ann:  colours{Paint: true, Wall: "white", Door: "brown"},
		},
		"right only together, but shares are drawn apart": {
			wall: []*flagsv1.Rule{{Percent: 1, Value: brown}},
			door: []*flagsv1.Rule{{Percent: 1, Value: red}},
			want: "for those with wall brown: " + errClash.Error(),
			ann:  colours{Paint: true, Wall: "white", Door: "brown"},
		},
		"shares of everyone": {
			wall: []*flagsv1.Rule{{Percent: 100, Value: brown}},
			door: []*flagsv1.Rule{{Percent: 100, Value: red}},
			ann:  colours{Paint: true, Wall: "brown", Door: "red"},
		},
	} {
		n := palette.resolve(settings(map[string]*flagsv1.Setting{
			"paint": {Value: wbool(true)}, "wall": rules(tt.wall...), "door": rules(tt.door...),
		}), palette.unset())
		if got := errText(n.trouble(nil)); got != tt.want {
			t.Errorf("%s: refused as %q, not %q", name, got, tt.want)
		}
		for range 2 { // worked out, then remembered
			if got := n.of("ann"); got != tt.ann {
				t.Errorf("%s: ann has %+v, not %+v", name, got, tt.ann)
			}
		}
	}
}

// Use the full product right up to the limit. One more flag with 100
// shares would expand 1,024 prefixes to 102,400 keys before falling back.
func TestShareLimit(t *testing.T) {
	n := &snapshot[colours]{}
	for range 10 {
		n.ruled = append(n.ruled, ruled{upto: []float64{50}})
	}
	seen := map[string]bool{}
	for key := range n.keys() {
		seen[key] = true
	}
	if len(seen) != maxVariants {
		t.Fatalf("got %d combinations at the limit", len(seen))
	}
	var last ruled
	for i := range maxRules {
		last.upto = append(last.upto, float64(i+1))
	}
	n.ruled = append(n.ruled, last)
	clear(seen)
	for key := range n.keys() {
		seen[key] = true
	}
	// Each of the 10 half-shares, each of the 100 last shares, and no rule.
	if len(seen) != 10+maxRules+1 {
		t.Errorf("got %d distinct combinations above the limit", len(seen))
	}
}

// With more combinations of shares than are looked at, each is looked at
// alone.
func TestManyShares(t *testing.T) {
	type many struct{ A, B, C, D, E, F, G, H, I, J, K, L bool }
	refuse := false
	set := Define("many", many{}, func(s *Schema[many], _ *many) {
		s.Check(func(c *many) error {
			if refuse && c.L {
				return errClash
			}
			return nil
		})
	})
	flags := map[string]*flagsv1.Setting{}
	for _, f := range set.fields {
		flags[f.name] = rules(&flagsv1.Rule{Percent: 50, Value: wbool(true)})
	}
	n := set.resolve(settings(flags), set.unset())
	if err := n.trouble(nil); err != nil {
		t.Error(err)
	}
	refuse = true
	if err := n.trouble(nil); !errors.Is(err, errClash) {
		t.Errorf("got %v", err)
	}
}

// A snapshot remembers so many combinations of rules, and works out the rest.
func TestManyVariants(t *testing.T) {
	type many struct{ A, B, C, D, E, F, G, H, I, J, K, L bool }
	set := Define("many", many{}, nil)
	flags := map[string]*flagsv1.Setting{}
	for _, f := range set.fields {
		flags[f.name] = rules(&flagsv1.Rule{Percent: 50, Value: wbool(true)})
	}
	n := set.resolve(settings(flags), set.unset())
	// Concurrent first reads of the same key must not use up extra slots.
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			for i := range 1_000 {
				n.of(fmt.Sprint(i))
			}
		})
	}
	readers.Wait()

	first := map[string]many{}
	for range 2 {
		for i := range 10_000 {
			who := fmt.Sprint(i)
			got := n.of(who)
			if was, ok := first[who]; ok && was != got {
				t.Fatalf("%s has %+v, then %+v", who, was, got)
			}
			first[who] = got
		}
	}
	got := 0
	n.variants.Range(func(_, _ any) bool {
		got++
		return true
	})
	if got != maxVariants {
		t.Errorf("%d are remembered, not %d", got, maxVariants)
	}
}

func BenchmarkGet(b *testing.B) {
	l := palette.live(palette.unset())
	for b.Loop() {
		_ = l.Get()
	}
}

func BenchmarkFor(b *testing.B) {
	ctx := WithSubject(b.Context(), "user-42")
	one := rules(&flagsv1.Rule{Percent: 100, Value: wstr("red")})
	for name, flags := range map[string]map[string]*flagsv1.Setting{
		"no rules": nil,
		"one rule": {"door": one},
	} {
		b.Run(name, func(b *testing.B) {
			l := palette.live(palette.resolve(settings(flags), palette.unset()))
			b.ReportAllocs()
			for b.Loop() {
				_ = l.For(ctx)
			}
		})
	}
}
