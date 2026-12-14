package flags

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"braid.services/actor"
	"braid.services/leader"
	"braid.services/proc"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

// ErrChanged is the answer to a change made for a version of the set that is
// no longer the last.
var ErrChanged = errors.New("flags: the set was changed meanwhile")

// maxState bounds what all sets are set to, encoded: leader sends the whole
// of it to each voter at every change.
const maxState = 1 << 20

// pushTimeout bounds how long a change waits for nodes that no link leads
// to. Those it passes over ask again by themselves.
const pushTimeout = time.Second

// Authority is the one process of a cluster that keeps what flags are set
// to, for leader.Start or leader.Child to run on the leader of cluster:
//
//	_, err := leader.Start(node, flags.Authority(cluster, leader.File("flags.state")))
//
// Each voter runs it with a Store of its own. It knows no service's flags,
// so the voters need not run the services, nor be built with them.
//
// The Spec returned has leader's default timeouts, which may be changed.
func Authority(cluster leader.Cluster, store leader.Store) leader.Spec[*flagsv1.State] {
	return leader.Spec[*flagsv1.State]{
		Cluster: cluster,
		Store:   store,
		Singleton: func(lease *leader.Lease[*flagsv1.State], state *flagsv1.State) (actor.ChildSpec, error) {
			return actor.Child(authorityName(cluster), func() *authority {
				return &authority{lease: lease, state: state, followers: map[proc.PID]string{}}
			}, proc.WithLabel("flags.authority")), nil
		},
	}
}

// authorityName is the name the authority of cluster has on its node.
func authorityName(cluster leader.Cluster) string { return "flags.authority:" + cluster.Name }

type authority struct {
	actor.CallsOnly[proto.Message]
	lease     *leader.Lease[*flagsv1.State]
	state     *flagsv1.State      // replaced, never modified: nodes are sent parts of it
	followers map[proc.PID]string // the set each follows
}

// Init gives a State that never was an origin of its own, before any node
// hears of it.
func (a *authority) Init(ctx context.Context) error {
	if a.state.GetOrigin() != "" {
		return nil
	}
	return a.keep(ctx, &flagsv1.State{Origin: rand.Text()})
}

// keep makes next the state once a majority of the voters holds it. It waits
// for that for as long as this node leads, whatever the caller's deadline, so
// that the authority always knows what it keeps.
func (a *authority) keep(ctx context.Context, next *flagsv1.State) error {
	if err := a.lease.Checkpoint(proc.Self(ctx).Context(), next); err != nil {
		return fmt.Errorf("flags: not known to be kept, as this node leads no more: %w", err)
	}
	a.state = next
	return nil
}

func (a *authority) HandleCall(ctx context.Context, req proto.Message) (proto.Message, error) {
	switch r := req.(type) {
	case *flagsv1.Read:
		return a.settings(r.GetSet()), nil
	case *flagsv1.Follow:
		self, pid := proc.Self(ctx), proc.Sender(ctx)
		if _, ok := a.followers[pid]; !ok {
			self.Monitor(pid)
		}
		a.followers[pid] = r.GetSet()
		return &flagsv1.Followed{Authority: self.PID().Proto(), Settings: a.settings(r.GetSet())}, nil
	case *flagsv1.Put:
		s, err := a.put(ctx, r)
		if err != nil {
			return nil, err
		}
		if err := actor.Later(ctx).Reply(s, nil); err != nil {
			actor.Log(ctx).Warn("flags: a change was kept, but its caller was not told", "set", s.GetSet(), "error", err)
		}
		a.push(ctx, s)
		return nil, actor.ErrNoReply
	}
	return nil, fmt.Errorf("flags: the authority takes no %s", proto.MessageName(req))
}

func (a *authority) HandleDown(_ context.Context, d proc.Down) error {
	delete(a.followers, d.PID)
	return nil
}

func (a *authority) settings(set string) *flagsv1.Settings {
	if s := a.state.GetSets()[set]; s != nil {
		return s
	}
	return &flagsv1.Settings{Set: set, Version: &flagsv1.Version{Origin: a.state.GetOrigin()}}
}

func (a *authority) put(ctx context.Context, r *flagsv1.Put) (*flagsv1.Settings, error) {
	last := a.settings(r.GetSet())
	if !proto.Equal(r.GetVersion(), last.GetVersion()) {
		return nil, ErrChanged
	}
	s := &flagsv1.Settings{
		Set:     r.GetSet(),
		Version: &flagsv1.Version{Origin: a.state.GetOrigin(), Number: last.GetVersion().GetNumber() + 1},
		Flags:   r.GetFlags(),
	}
	next := proto.CloneOf(a.state)
	if next.Sets == nil {
		next.Sets = map[string]*flagsv1.Settings{}
	}
	next.Sets[s.Set] = s
	if n := proto.Size(next); n > maxState {
		return nil, fmt.Errorf("flags: all that is set would come to %d bytes, over %d", n, maxState)
	}
	return s, a.keep(ctx, next)
}

// push sends s to the nodes that follow its set.
func (a *authority) push(ctx context.Context, s *flagsv1.Settings) {
	self := proc.Self(ctx)
	ctx, cancel := context.WithTimeout(self.Context(), pushTimeout)
	defer cancel()
	for pid, set := range a.followers {
		if set == s.GetSet() {
			_ = proc.AddrOf[*flagsv1.Settings](pid).Send(ctx, self, s) // one missed asks again
		}
	}
}

// edit is the flags of last once every edit of c is made, if the set takes
// them.
func (s *Set[C]) edit(last *flagsv1.Settings, c *flagsv1.Change, now *flagsv1.Setting) (map[string]*flagsv1.Setting, error) {
	if len(c.GetEdits()) == 0 {
		return nil, errors.New("flags: a change with no edits")
	}
	next := proto.CloneOf(last)
	if next.Flags == nil {
		next.Flags = map[string]*flagsv1.Setting{}
	}
	var edited []string
	for _, e := range c.GetEdits() {
		name := e.GetFlag()
		if _, ok := s.byName[name]; !ok {
			return nil, fmt.Errorf("flags: %s has no flag %q", s.name, name)
		}
		if slices.Contains(edited, name) {
			return nil, fmt.Errorf("flags: two edits of %s", name)
		}
		edited = append(edited, name)
		setting := proto.CloneOf(now)
		setting.Value, setting.Rules = e.GetValue(), e.GetRules()
		next.Flags[name] = setting
	}
	if err := s.resolve(next, s.unset()).trouble(edited); err != nil {
		return nil, fmt.Errorf("flags: %w", err)
	}
	return next.Flags, nil
}
