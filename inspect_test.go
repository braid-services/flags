package flags_test

import (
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

// inspected is a world whose nodes each serve an Inspector, s1's with
// actions and s2's without.
func inspected(t *testing.T) *world {
	ins := map[string]*inspect.Inspector{}
	for _, n := range []string{"v1", "v2", "v3", "s2"} {
		ins[n] = inspect.New()
	}
	ins["s1"] = inspect.New(inspect.AllowActions())
	return newWorld(t,
		proctest.WithConfig(func(name string, c *proc.Config) { c.Hooks = append(c.Hooks, ins[name].Hooks()) }),
		proctest.WithServices(func(n *proc.Node, s *grpc.Server) { ins[n.ID().Name].Register(s, n) }))
}

// call calls a process through a node's Inspector, as a console does.
func call(t *testing.T, c inspectv1.InspectorClient, name string, req proto.Message) (proto.Message, error) {
	t.Helper()
	body, err := anypb.New(req)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Call(soon(t), &inspectv1.CallRequest{Target: &inspectv1.Target{Kind: &inspectv1.Target_Name{Name: name}}, Body: body})
	if err != nil {
		return nil, err
	}
	return resp.GetBody().UnmarshalNew()
}

// A console needs a node's Inspector and nothing else: it finds the sets the
// node runs, reads what each flag is and may be, and changes them.
func TestThroughTheInspector(t *testing.T) {
	w := inspected(t)
	start(w, "s1", checkout)
	far := start(w, "s2", checkout)
	c := inspectv1.NewInspectorClient(w.Conn("s1"))

	list, err := c.ListProcesses(soon(t), &inspectv1.ListProcessesRequest{Label: flags.ProcessLabel})
	if err != nil || len(list.GetProcesses()) != 1 {
		t.Fatalf("the sets of s1: %v, %v", list, err)
	}
	name := list.GetProcesses()[0].GetName()

	m, err := call(t, c, name, &flagsv1.Describe{})
	if err != nil {
		t.Fatal(err)
	}
	f := flagOf(m.(*flagsv1.Described), "loyalty")
	if f.GetHelp() != "Show the loyalty discount." || f.GetDefault().GetKind() == nil || len(f.GetNeeds()) != 2 || f.GetNeeds()[1].GetValues()[0].GetString_() != "turbo" {
		t.Errorf("loyalty is described as %v", f)
	}
	if f := flagOf(m.(*flagsv1.Described), "price-timeout"); f.GetMax().GetDuration().GetSeconds() != 10 {
		t.Errorf("price-timeout is described as %v", f)
	}

	if _, err := call(t, c, name, &flagsv1.Change{Edits: []*flagsv1.Edit{set("engine", str(Turbo))}, By: "ann"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the other node reads the change", func() bool { return far.Get().Engine == Turbo })

	_, err = call(t, c, name, &flagsv1.Change{Edits: []*flagsv1.Edit{set("engine", str("fast"))}})
	if s := status.Convert(err); s.Code() != codes.Unknown || !strings.Contains(s.Message(), "fast is none of classic, turbo") {
		t.Errorf("a wrong value: %v", err)
	}
	if _, err := call(t, inspectv1.NewInspectorClient(w.Conn("s2")), name, &flagsv1.Describe{}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("on a node that allows no actions: %v", err)
	}
}
