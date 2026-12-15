package flags

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"braid.services/actor"
	"braid.services/leader"
	"braid.services/proc"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

const (
	// askTimeout bounds one search for the authority.
	askTimeout = 10 * time.Second
	// askPause is the wait between two searches that failed.
	askPause = 250 * time.Millisecond
	// recheck is how often a node asks for the settings anew, in case it was
	// not told of a change.
	recheck = 30 * time.Second
	// changesAtOnce is how many changes a node passes on at once.
	changesAtOnce = 4
)

// callerKey is the metadata in which an Inspector says who called it:
// braid.services/inspect's CallerKey, which only the tests import.
const callerKey = "braid.inspect.caller"

// subjectKey is the metadata that says whom a request is about.
const subjectKey = "braid.flags.subject"

// WithSubject says whom the code run with the context returned, and every
// process it sends to or calls, on any node, reads flags for. A subject is
// any string that stays the same for one user, or whatever else the rules
// tell apart: an ID, rather than a name or an address, as it travels with
// every message and may be traced.
func WithSubject(ctx context.Context, subject string) context.Context {
	return proc.WithMetadata(ctx, proc.Metadata{subjectKey: subject})
}

// Subject is whom ctx is about, or empty.
func Subject(ctx context.Context) string { return proc.MetadataFrom(ctx)[subjectKey] }

// Live is a service's flags as they are now on one node. Any goroutine may
// read them, at the cost of a copy of C: nothing is asked of another process
// for it.
type Live[C any] struct {
	set       *Set[C]
	cluster   leader.Cluster
	now       atomic.Pointer[snapshot[C]]
	following atomic.Bool
	ready     chan struct{} // closed once the authority has answered

	mu sync.Mutex // serializes updates, including delivery of callbacks

	onChangeMu sync.Mutex // protects registration, not callback execution
	changed    []func(old, new C)
}

// Start has the node n follow what the set is set to in the authority that
// cluster runs (Authority), and answer those who ask for the set or change
// it there. It returns at once: until the authority has answered, which
// Ready waits for, the flags are at their defaults. Whenever the authority
// cannot be reached, they stay as they were.
//
// A node runs a set once; proc.ErrNameTaken says it does already.
func (s *Set[C]) Start(n *proc.Node, cluster leader.Cluster) (*Live[C], error) {
	l := s.live(s.unset())
	l.cluster = cluster
	_, err := actor.Supervise(n, actor.Spec{Children: []actor.ChildSpec{
		actor.ChildFunc("", l.follow, proc.WithLabel("flags.follower")),
		actor.Child(ProcessName(s.name), func() *agent[C] {
			return &agent[C]{live: l, changes: actor.NewWorkers(changesAtOnce).Label("flags.change")}
		}, proc.WithLabel(ProcessLabel), proc.WithInspect(l.inspect)),
	}}, proc.WithLabel("flags.supervisor"))
	if err != nil {
		return nil, fmt.Errorf("flags: %s: %w", s.name, err)
	}
	return l, nil
}

// ProcessLabel is the label of the process that holds a set on each node
// that runs it, and takes braid.flags.v1's Describe and Change.
const ProcessLabel = "flags.set"

// ProcessName is the name of that process for the set called set.
func ProcessName(set string) string { return "flags:" + set }

// Fixed is the set with the flags that edit sets, for a test: no node runs
// it and nothing changes it. It panics if the service could never read them
// so, as a flag whose needs are not met.
func (s *Set[C]) Fixed(edit func(c *C)) *Live[C] {
	n := s.unset()
	edit(&n.wanted)
	n.base = s.held(n.wanted)
	for _, i := range s.order {
		f := s.fields[i]
		base := reflect.ValueOf(&n.base).Elem()
		if unmet := s.unmet(f, base); len(unmet) > 0 && !f.in(reflect.ValueOf(&n.wanted).Elem()).Equal(f.def) {
			panic(fmt.Sprintf("flags: %s: %s needs %s", s.name, f.name, strings.Join(s.names(unmet), " and ")))
		}
	}
	for _, f := range s.fields {
		if err := f.validate(f.in(reflect.ValueOf(&n.base).Elem())); err != nil {
			panic(fmt.Sprintf("flags: %s: %s: %v", s.name, f.name, err))
		}
	}
	if err := s.check(&n.base); err != nil {
		panic(fmt.Sprintf("flags: %s: %v", s.name, err))
	}
	l := s.live(n)
	close(l.ready)
	return l
}

func (s *Set[C]) live(n *snapshot[C]) *Live[C] {
	l := &Live[C]{set: s, ready: make(chan struct{})}
	l.now.Store(n)
	return l
}

// names is the names of fields.
func (s *Set[C]) names(fields []int) []string {
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = s.fields[f].name
	}
	return names
}

// Get is the flags for no subject in particular: what no rule speaks of.
func (l *Live[C]) Get() C { return l.now.Load().base }

// For is the flags for the subject of ctx (WithSubject), or Get's if it has
// none. All of them are of one moment, and of one subject: read them once
// for a piece of work that they must agree throughout.
func (l *Live[C]) For(ctx context.Context) C { return l.now.Load().of(Subject(ctx)) }

// Ready waits until the authority has said what the flags are set to, or
// returns why ctx ended. It is an error too if the service's checks refuse
// what they are set to, as those of a new version may: the flags are then not
// what people set, and a program that stops for it stops its deploy.
func (l *Live[C]) Ready(ctx context.Context) error {
	select {
	case <-l.ready:
	case <-ctx.Done():
		return fmt.Errorf("flags: %s: no answer from the authority: %w", l.set.name, context.Cause(ctx))
	}
	if err := l.now.Load().refused; err != nil {
		return fmt.Errorf("flags: %s: what is set is refused: %w", l.set.name, err)
	}
	return nil
}

// OnChange has changed told whenever what Get returns changes, from then
// on: to resize a pool, say. It is told of one change at a time, in their
// order, and the next waits for it, so it should not block.
func (l *Live[C]) OnChange(changed func(old, new C)) {
	l.onChangeMu.Lock()
	defer l.onChangeMu.Unlock()
	l.changed = append(l.changed, changed)
}

// take returns false if the origin must be confirmed by asking again.
// Only a reply can switch histories, and only if the history we were
// following when we asked (before) is still current. Pushes pass nil.
func (l *Live[C]) take(settings *flagsv1.Settings, before *snapshot[C], log *slog.Logger) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	old := l.now.Load()
	was, is := old.settings.GetVersion(), settings.GetVersion()
	if is.GetOrigin() == was.GetOrigin() {
		if is.GetNumber() <= was.GetNumber() {
			return true
		}
	} else if before == nil || before.settings.GetVersion().GetOrigin() != was.GetOrigin() {
		return false
	}
	next := l.set.resolve(settings, old)
	l.onChangeMu.Lock()
	l.now.Store(next)
	callbacks := l.changed // registration only appends
	l.onChangeMu.Unlock()
	if next.refused != nil {
		log.Warn("flags: what is set is refused, so the flags stay as they were", "set", l.set.name, "version", is.GetNumber(), "error", next.refused)
	}
	for _, i := range slices.Sorted(maps.Keys(next.problems)) {
		log.Warn("flags: a setting is not taken", "set", l.set.name, "version", is.GetNumber(), "flag", l.set.fields[i].name, "error", next.problems[i])
	}
	select {
	case <-l.ready:
	default:
		close(l.ready)
	}
	if any(old.base) != any(next.base) {
		for _, changed := range callbacks {
			changed(old.base, next.base)
		}
	}
	return true
}

// follow is the process that keeps the node's flags those of the authority.
func (l *Live[C]) follow(p *proc.Process[*flagsv1.Settings]) error {
	defer l.following.Store(false)
	for warned := false; ; {
		ref, err := l.ask(p)
		l.following.Store(err == nil)
		if err != nil {
			if p.Context().Err() == nil && !warned {
				p.Log().Warn("flags: no answer from the authority; the flags stay as they are", "set", l.set.name, "error", err)
				warned = true
			}
			if err := l.listen(p, proc.Ref{}, askPause); err != nil {
				return err
			}
			continue
		}
		if warned {
			p.Log().Info("flags: the authority answers", "set", l.set.name)
			warned = false
		}
		err = l.listen(p, ref, recheck)
		p.Demonitor(ref)
		if err != nil {
			return err
		}
	}
}

// ask finds the authority, takes the settings it has, and watches it.
func (l *Live[C]) ask(p *proc.Process[*flagsv1.Settings]) (proc.Ref, error) {
	ctx, cancel := context.WithTimeout(p.Context(), askTimeout)
	defer cancel()
	for {
		before := l.now.Load()
		f, err := l.cluster.Call[*flagsv1.Followed](ctx, p, authorityName(l.cluster), &flagsv1.Follow{Set: l.set.name})
		if err != nil {
			return proc.Ref{}, err
		}
		if l.take(f.GetSettings(), before, p.Log()) {
			return p.Monitor(proc.PIDFromProto(f.GetAuthority())), nil
		}
	}
}

// listen takes the settings the authority sends, for d or until it is gone.
// Its error is the process's end.
func (l *Live[C]) listen(p *proc.Process[*flagsv1.Settings], authority proc.Ref, d time.Duration) error {
	until := time.Now().Add(d)
	for {
		m, err := p.ReceiveTimeout(max(0, time.Until(until)))
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return nil
		case err != nil:
			return err
		case m.Down == nil:
			if !l.take(m.Body, nil, p.Log()) {
				return nil
			}
		case m.Down.Ref == authority:
			l.following.Store(false)
			return nil
		}
	}
}

// agent is the process that answers for the set on its node.
type agent[C any] struct {
	actor.CallsOnly[proto.Message]
	live    *Live[C]
	changes *actor.Workers
}

func (a *agent[C]) HandleCall(ctx context.Context, req proto.Message) (proto.Message, error) {
	switch r := req.(type) {
	case *flagsv1.Describe:
		return a.live.describe(), nil
	case *flagsv1.Change:
		return nil, a.changes.ReplyLater(ctx, func(ctx context.Context) (*flagsv1.Described, error) { return a.live.change(ctx, r) })
	}
	return nil, fmt.Errorf("flags: %s takes no %s", ProcessName(a.live.set.name), proto.MessageName(req))
}

// change has the authority take c, if the set does, and returns the set as
// it is then. The node that is asked checks a change: the authority knows no
// set.
func (l *Live[C]) change(ctx context.Context, c *flagsv1.Change) (*flagsv1.Described, error) {
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	self, authority := proc.Self(ctx), authorityName(l.cluster)
	now := &flagsv1.Setting{By: c.GetBy(), Why: c.GetWhy(), At: timestamppb.Now(), Caller: proc.MetadataFrom(ctx)[callerKey]}
	for {
		before := l.now.Load()
		last, err := l.cluster.Call[*flagsv1.Settings](ctx, self, authority, &flagsv1.Read{Set: l.set.name})
		if err != nil {
			return nil, err
		}
		if c.GetIfVersion() != nil && !proto.Equal(c.GetIfVersion(), last.GetVersion()) {
			return nil, ErrChanged
		}
		flags, err := l.set.edit(last, c, now)
		if err != nil {
			return nil, err
		}
		got, err := l.cluster.Call[*flagsv1.Settings](ctx, self, authority, &flagsv1.Put{Set: l.set.name, Version: last.GetVersion(), Flags: flags})
		if errors.Is(err, ErrChanged) && c.GetIfVersion() == nil {
			continue
		}
		if err != nil {
			return nil, err
		}
		l.take(got, before, self.Log())
		return l.describe(), nil
	}
}

// status is the part of a flag that both Describe and inspection show.
// Keep the Go value for inspection, including any String method it has.
func (n *snapshot[C]) status(i int) (value reflect.Value, heldBy []string, problem string) {
	f := n.set.fields[i]
	base := reflect.ValueOf(&n.base).Elem()
	return f.in(base), n.set.names(n.set.unmet(f, base)), errText(n.problems[i])
}

// describe is the set as the node reads it.
func (l *Live[C]) describe() *flagsv1.Described {
	n := l.now.Load()
	d := &flagsv1.Described{
		Set:       l.set.name,
		Version:   proto.CloneOf(n.settings.GetVersion()),
		Following: l.following.Load(),
		Problem:   errText(n.refused),
	}
	for i, f := range l.set.fields {
		value, heldBy, problem := n.status(i)
		w := &flagsv1.Flag{
			Name:    f.name,
			Help:    f.help,
			Default: encode(f.def),
			Options: encoded(f.options),
			Setting: proto.CloneOf(n.settings.GetFlags()[f.name]),
			Value:   encode(value),
			HeldBy:  heldBy,
			Problem: problem,
		}
		if f.min.IsValid() {
			w.Min, w.Max = encode(f.min), encode(f.max)
		}
		for _, need := range f.needs {
			w.Needs = append(w.Needs, &flagsv1.Need{Flag: l.set.fields[need.field].name, Values: encoded(need.values)})
		}
		d.Flags = append(d.Flags, w)
	}
	for _, name := range slices.Sorted(maps.Keys(n.settings.GetFlags())) {
		if _, ok := l.set.byName[name]; !ok {
			d.Unknown = append(d.Unknown, name)
		}
	}
	return d
}

func encoded(values []reflect.Value) []*flagsv1.Value {
	var ws []*flagsv1.Value
	for _, v := range values {
		ws = append(ws, encode(v))
	}
	return ws
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// inspect is what a console shows of the process: each flag as the node
// reads it, and what else there is to know of it.
func (l *Live[C]) inspect() map[string]string {
	n := l.now.Load()
	m := map[string]string{
		"(version)":   strconv.FormatUint(n.settings.GetVersion().GetNumber(), 10),
		"(following)": strconv.FormatBool(l.following.Load()),
	}
	if n.refused != nil {
		m["(problem)"] = n.refused.Error()
	}
	wanted := reflect.ValueOf(&n.wanted).Elem()
	for i, f := range l.set.fields {
		value, heldBy, problem := n.status(i)
		s := text(value)
		if len(heldBy) > 0 && !f.in(wanted).Equal(f.def) {
			s += ", set to " + text(f.in(wanted)) + " but needs " + strings.Join(heldBy, " and ")
		}
		if slices.ContainsFunc(n.ruled, func(r ruled) bool { return r.field == i }) {
			s += ", otherwise for some"
		}
		if problem != "" {
			s += ", set wrong: " + problem
		}
		m[f.name] = s
	}
	return m
}
