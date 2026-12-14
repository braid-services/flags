package flags_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"braid.services/flags"
	"braid.services/leader"
	"braid.services/proc"
	"braid.services/proc/proctest"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

type Engine string

const (
	Classic Engine = "classic"
	Turbo   Engine = "turbo"
)

// Config is the checkout's flags in these tests.
type Config struct {
	NewPricing   bool          `help:"Price orders with the new engine."`
	PriceTimeout time.Duration `help:"How long to wait for a price."`
	Engine       Engine
	Loyalty      bool    `help:"Show the loyalty discount."`
	Discount     float64 `flag:"loyalty-percent"`
	Retry        struct {
		Max  uint8
		Wait time.Duration
	}
}

func defaults() Config {
	c := Config{PriceTimeout: 2 * time.Second, Engine: Classic, Discount: 5}
	c.Retry.Max, c.Retry.Wait = 3, 100*time.Millisecond
	return c
}

var errSlow = errors.New("the retries would outlast the price's timeout")

func describe(s *flags.Schema[Config], c *Config) {
	s.Between(&c.PriceTimeout, 100*time.Millisecond, 10*time.Second)
	s.Between(&c.Discount, 0, 50)
	s.OneOf(&c.Engine, Classic, Turbo)
	s.Needs(&c.Loyalty, flags.On(&c.NewPricing), flags.Is(&c.Engine, Turbo))
	s.Needs(&c.Discount, flags.On(&c.Loyalty))
	s.Check(func(c *Config) error {
		if time.Duration(c.Retry.Max)*c.Retry.Wait > c.PriceTimeout {
			return errSlow
		}
		return nil
	})
}

var checkout = flags.Define("checkout", defaults(), describe)

func boolean(b bool) *flagsv1.Value  { return &flagsv1.Value{Kind: &flagsv1.Value_Bool{Bool: b}} }
func integer(i int64) *flagsv1.Value { return &flagsv1.Value{Kind: &flagsv1.Value_Int{Int: i}} }
func float(f float64) *flagsv1.Value { return &flagsv1.Value{Kind: &flagsv1.Value_Float{Float: f}} }
func str[S ~string](s S) *flagsv1.Value {
	return &flagsv1.Value{Kind: &flagsv1.Value_String_{String_: string(s)}}
}
func duration(d time.Duration) *flagsv1.Value {
	return &flagsv1.Value{Kind: &flagsv1.Value_Duration{Duration: durationpb.New(d)}}
}

func set(flag string, v *flagsv1.Value, rules ...*flagsv1.Rule) *flagsv1.Edit {
	return &flagsv1.Edit{Flag: flag, Value: v, Rules: rules}
}

// world is a cluster of three voters that run the authority, and the nodes
// s1 and s2, which do not vote.
type world struct {
	*proctest.Cluster
	t       *testing.T
	cluster leader.Cluster
	stores  map[string]leader.Store
}

func newWorld(t *testing.T, opts ...proctest.Option) *world {
	w := &world{
		Cluster: proctest.NewWith(t, opts, "v1", "v2", "v3", "s1", "s2"),
		t:       t,
		cluster: leader.Cluster{Name: "flags", Voters: []string{"v1", "v2", "v3"}},
		stores:  map[string]leader.Store{},
	}
	for _, v := range w.cluster.Voters {
		w.stores[v] = leader.Memory()
		w.vote(v)
	}
	return w
}

func (w *world) vote(node string) {
	w.t.Helper()
	if _, err := leader.Start(w.Node(node), flags.Authority(w.cluster, w.stores[node])); err != nil {
		w.t.Fatal(err)
	}
}

// leads is the voter that leads.
func (w *world) leads() string {
	w.t.Helper()
	for {
		for _, v := range w.cluster.Voters {
			if i, err := w.cluster.Status(w.t.Context(), w.Node("s1"), v); err == nil && i.Role == leader.Leader && !i.Singleton.IsZero() {
				return v
			}
		}
		if w.t.Context().Err() != nil {
			w.t.Fatal("no leader")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// start has node run the set, and waits for what it is set to.
func start[C any](w *world, node string, s *flags.Set[C]) *flags.Live[C] {
	w.t.Helper()
	l, err := s.Start(w.Node(node), w.cluster)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := l.Ready(soon(w.t)); err != nil {
		w.t.Fatal(err)
	}
	return l
}

func soon(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func agent(node string) proc.Addr[*flagsv1.Change] {
	return proc.Named[*flagsv1.Change](node, flags.ProcessName("checkout"))
}

// change has node change the checkout.
func (w *world) change(node string, edits ...*flagsv1.Edit) (*flagsv1.Described, error) {
	return agent(node).Call[*flagsv1.Described](soon(w.t), w.Node(node), &flagsv1.Change{Edits: edits, By: "ann", Why: "a test"})
}

func (w *world) mustChange(node string, edits ...*flagsv1.Edit) *flagsv1.Described {
	w.t.Helper()
	d, err := w.change(node, edits...)
	if err != nil {
		w.t.Fatal(err)
	}
	return d
}

func flagOf(d *flagsv1.Described, name string) *flagsv1.Flag {
	for _, f := range d.GetFlags() {
		if f.GetName() == name {
			return f
		}
	}
	return nil
}

// buffer is a log that nodes write while a test reads it.
type buffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not in time: %s", what)
		}
	}
}
