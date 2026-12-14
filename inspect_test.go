package flags_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"braid.services/flags"
	"braid.services/inspect"
	"braid.services/proc"
	"braid.services/proc/proctest"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
	inspectv1 "braid.services/inspect/proto/braid/inspect/v1"
)

// inspected is a world whose nodes each serve an Inspector. s1's allows
// what the README says a console needs, and nothing else, and knows its
// caller as "the console". The others' allow nothing.
func inspected(t *testing.T) *world {
	ins := map[string]*inspect.Inspector{}
	for _, n := range []string{"v1", "v2", "v3", "s2"} {
		ins[n] = inspect.New()
	}
	ins["s1"] = inspect.New(
		inspect.AllowQueries(flags.ProcessLabel, &flagsv1.Describe{}),
		inspect.AllowCalls(flags.ProcessLabel, &flagsv1.Change{}),
		inspect.WithCaller(func(context.Context) string { return "the console" }),
	)
	return newWorld(t,
		proctest.WithConfig(func(name string, c *proc.Config) { c.Hooks = append(c.Hooks, ins[name].Hooks()) }),
		proctest.WithServices(func(n *proc.Node, s *grpc.Server) { ins[n.ID().Name].Register(s, n) }))
}

// console is a console of one node: it has the node's Inspector, and nothing
// else.
type console struct {
	*testing.T
	inspectv1.InspectorClient
}

// sets is the names of the processes that hold the node's sets.
func (c console) sets() []string {
	c.Helper()
	list, err := c.ListProcesses(soon(c.T), &inspectv1.ListProcessesRequest{Label: flags.ProcessLabel})
	if err != nil {
		c.Fatal(err)
	}
	var names []string
	for {
		page, err := list.Recv()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil {
			c.Fatal(err)
		}
		for _, p := range page.GetProcesses() {
			names = append(names, p.GetName())
		}
	}
}

func (c console) describe(name string) (*flagsv1.Described, error) {
	c.Helper()
	resp, err := c.Query(soon(c.T), &inspectv1.QueryRequest{Target: named(name), Body: packed(c.T, &flagsv1.Describe{})})
	return described(c.T, resp.GetBody(), err)
}

func (c console) change(name string, change *flagsv1.Change) (*flagsv1.Described, error) {
	c.Helper()
	resp, err := c.Call(soon(c.T), &inspectv1.CallRequest{Target: named(name), Body: packed(c.T, change)})
	return described(c.T, resp.GetBody(), err)
}

func named(name string) *inspectv1.Target {
	return &inspectv1.Target{Kind: &inspectv1.Target_Name{Name: name}}
}

func packed(t *testing.T, m proto.Message) *anypb.Any {
	t.Helper()
	body, err := anypb.New(m)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func described(t *testing.T, body *anypb.Any, err error) (*flagsv1.Described, error) {
	t.Helper()
	if err != nil {
		return nil, err
	}
	d := &flagsv1.Described{}
	if err := body.UnmarshalTo(d); err != nil {
		t.Fatal(err)
	}
	return d, nil
}

// A console needs a node's Inspector and nothing else: it finds the sets the
// node runs, reads what each flag is and may be, and changes them.
func TestThroughTheInspector(t *testing.T) {
	w := inspected(t)
	start(w, "s1", checkout)
	far := start(w, "s2", checkout)
	c := console{t, inspectv1.NewInspectorClient(w.Conn("s1"))}

	sets := c.sets()
	if len(sets) != 1 {
		t.Fatalf("the sets of s1: %v", sets)
	}
	name := sets[0]

	d, err := c.describe(name)
	if err != nil {
		t.Fatal(err)
	}
	f := flagOf(d, "loyalty")
	if f.GetHelp() != "Show the loyalty discount." || f.GetDefault().GetKind() == nil || len(f.GetNeeds()) != 2 || f.GetNeeds()[1].GetValues()[0].GetString_() != "turbo" {
		t.Errorf("loyalty is described as %v", f)
	}
	if f := flagOf(d, "price-timeout"); f.GetMax().GetDuration().GetSeconds() != 10 {
		t.Errorf("price-timeout is described as %v", f)
	}

	if _, err := c.change(name, &flagsv1.Change{Edits: []*flagsv1.Edit{set("engine", str(Turbo))}, By: "ann"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the other node reads the change", func() bool { return far.Get().Engine == Turbo })

	_, err = c.change(name, &flagsv1.Change{Edits: []*flagsv1.Edit{set("engine", str("fast"))}})
	if s := status.Convert(err); s.Code() != codes.Unknown || !strings.Contains(s.Message(), "fast is none of classic, turbo") {
		t.Errorf("a wrong value: %v", err)
	}

	far2 := console{t, inspectv1.NewInspectorClient(w.Conn("s2"))}
	if _, err := far2.describe(name); status.Code(err) != codes.PermissionDenied {
		t.Errorf("described by a node that allows no queries: %v", err)
	}
	if _, err := far2.change(name, &flagsv1.Change{Edits: []*flagsv1.Edit{set("engine", str(Classic))}}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("changed through a node that allows no calls: %v", err)
	}
}

// A change keeps both who the client says makes it and whom the Inspector
// knows it came from. One that came through no Inspector has no caller.
func TestCaller(t *testing.T) {
	w := inspected(t)
	start(w, "s1", checkout)
	c := console{t, inspectv1.NewInspectorClient(w.Conn("s1"))}
	name := c.sets()[0]

	d, err := c.change(name, &flagsv1.Change{Edits: []*flagsv1.Edit{set("engine", str(Turbo))}, By: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	if s := flagOf(d, "engine").GetSetting(); s.GetBy() != "ann" || s.GetCaller() != "the console" {
		t.Errorf("changed through an Inspector, by %q from %q", s.GetBy(), s.GetCaller())
	}

	d, err = w.change("s1", set("new-pricing", boolean(true)))
	if err != nil {
		t.Fatal(err)
	}
	if s := flagOf(d, "new-pricing").GetSetting(); s.GetBy() != "ann" || s.GetCaller() != "" {
		t.Errorf("changed by a process of the cluster, by %q from %q", s.GetBy(), s.GetCaller())
	}
	if s := flagOf(d, "engine").GetSetting(); s.GetCaller() != "the console" {
		t.Errorf("after another flag was changed, engine was set from %q", s.GetCaller())
	}
}
