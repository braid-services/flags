package flags

import (
	"fmt"
	"iter"
	"reflect"
	"slices"
	"strings"
	"sync"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

// maxVariants is how many combinations of rules a snapshot keeps the values
// of. One past it is worked out each time it is asked for.
const maxVariants = 1024

// maxRules is how many rules a flag may have: which of them a subject falls
// under is kept in a byte.
const maxRules = 100

// snapshot is what a set reads as under some Settings. It never changes but
// for the variants it remembers.
type snapshot[C any] struct {
	set      *Set[C]
	settings *flagsv1.Settings
	// wanted is what the flags are set to, for no subject in particular;
	// base is what they read as, once Needs has had its say.
	wanted, base C
	ruled        []ruled
	// refused is why base is not of settings but of those before them.
	refused error
	// problems is why a flag's setting is not taken.
	problems map[int]error

	variants sync.Map   // rule key (string) to *C, written once and read many times
	mu       sync.Mutex // serializes insertions to enforce maxVariants
	cached   int
}

// ruled is a flag that some subjects have a value of their own of.
type ruled struct {
	field int
	seed  uint64
	named map[string]int // a subject's rule
	upto  []float64      // where each rule's share ends, in percent
	value []reflect.Value
}

// unset is the set with nothing set.
func (s *Set[C]) unset() *snapshot[C] {
	return &snapshot[C]{set: s, settings: &flagsv1.Settings{Set: s.name}, wanted: s.defaults, base: s.defaults}
}

// resolve is what the set reads as under settings. A setting this program
// does not take, as one a newer version of the service declared otherwise,
// leaves its flag at its default. Settings the service's checks refuse
// leave the flags as they were in last.
func (s *Set[C]) resolve(settings *flagsv1.Settings, last *snapshot[C]) *snapshot[C] {
	n := &snapshot[C]{set: s, settings: settings, wanted: s.defaults, problems: map[int]error{}}
	wanted := reflect.ValueOf(&n.wanted).Elem()
	for i, f := range s.fields {
		setting := settings.GetFlags()[f.name]
		if setting == nil {
			continue
		}
		// A value and its exceptions are one setting. Apply neither
		// until the node has accepted both.
		value := f.def
		if w := setting.GetValue(); w != nil {
			v, err := f.read(w)
			if err != nil {
				n.problems[i] = err
				continue
			}
			value = v
		}
		if len(setting.GetRules()) > 0 {
			r, err := s.rules(f, setting.GetRules())
			if err != nil {
				n.problems[i] = err
				continue
			}
			r.field = i
			n.ruled = append(n.ruled, r)
		}
		f.in(wanted).Set(value)
	}
	n.base = s.held(n.wanted)
	if n.refused = s.check(&n.base); n.refused != nil {
		n.wanted, n.base, n.ruled = last.wanted, last.base, last.ruled
	}
	return n
}

// rules reads a flag's rules, all of them or none.
func (s *Set[C]) rules(f *field, rules []*flagsv1.Rule) (ruled, error) {
	r := ruled{seed: seedOf(s.name, f.name), named: map[string]int{}}
	if len(rules) > maxRules {
		return r, fmt.Errorf("has %d rules, over %d", len(rules), maxRules)
	}
	var upto float64
	for i, rule := range rules {
		v, err := f.read(rule.GetValue())
		if err != nil {
			return r, fmt.Errorf("rule %d: %w", i+1, err)
		}
		if p := rule.GetPercent(); !(p >= 0 && p <= 100) { // NaN is neither
			return r, fmt.Errorf("rule %d: %v is not a percentage", i+1, p)
		}
		if rule.GetPercent() == 0 && len(rule.GetSubjects()) == 0 {
			return r, fmt.Errorf("rule %d is for nobody", i+1)
		}
		for _, subject := range rule.GetSubjects() {
			if _, taken := r.named[subject]; taken || subject == "" {
				return r, fmt.Errorf("rule %d: the subject %q is named twice, or empty", i+1, subject)
			}
			r.named[subject] = i
		}
		upto += rule.GetPercent()
		r.upto = append(r.upto, upto)
		r.value = append(r.value, v)
	}
	if upto > 100+1e-9 { // shares such as 33.4, 33.3 and 33.3 add up to a little over
		return r, fmt.Errorf("the rules' percentages add up to %v", upto)
	}
	return r, nil
}

// held is wanted with each flag whose needs are not met at its default.
func (s *Set[C]) held(wanted C) C {
	c := reflect.ValueOf(&wanted).Elem()
	for _, i := range s.order {
		f := s.fields[i]
		if len(s.unmet(f, c)) > 0 {
			f.in(c).Set(f.def)
		}
	}
	return wanted
}

// unmet is the fields that f needs and that are not what it needs in c.
func (s *Set[C]) unmet(f *field, c reflect.Value) []int {
	var is []int
	for _, n := range f.needs {
		if !oneOf(s.fields[n.field].in(c), n.values) {
			is = append(is, n.field)
		}
	}
	return is
}

// rule is the rule subject falls under, from 1, or 0 for none.
func (r *ruled) rule(subject string) int {
	if i, ok := r.named[subject]; ok {
		return i + 1
	}
	p := percentile(r.seed, subject)
	for i, upto := range r.upto {
		if p < upto {
			return i + 1
		}
	}
	return 0
}

// drawn is the rules that subjects no rule names may fall under, 0 for none
// among them unless the shares leave nobody out.
func (r *ruled) drawn() []byte {
	var rules []byte
	last := 0.0
	for i, upto := range r.upto {
		if upto > last {
			rules = append(rules, byte(i+1))
		}
		last = upto
	}
	if last < 100 {
		rules = append(rules, 0)
	}
	return rules
}

// of is what the set reads as for subject: for no one in particular if it is
// empty.
func (n *snapshot[C]) of(subject string) C {
	if subject == "" || len(n.ruled) == 0 {
		return n.base
	}
	var buf [16]byte
	key, some := n.key(buf[:0], subject)
	if !some {
		return n.base
	}
	if c, ok := n.variants.Load(string(key)); ok {
		return *c.(*C)
	}
	return n.variant(string(key))
}

// key is the rules subject falls under, one byte per ruled flag, appended
// to buf, and whether there are any.
func (n *snapshot[C]) key(buf []byte, subject string) (key []byte, some bool) {
	for i := range n.ruled {
		rule := n.ruled[i].rule(subject)
		buf, some = append(buf, byte(rule)), some || rule > 0
	}
	return buf, some
}

// given is what the set reads as for those who fall under the rules of key,
// whatever the checks say.
func (n *snapshot[C]) given(key string) C {
	wanted := n.wanted
	c := reflect.ValueOf(&wanted).Elem()
	for i, r := range n.ruled {
		if rule := key[i]; rule > 0 {
			n.set.fields[r.field].in(c).Set(r.value[rule-1])
		}
	}
	return n.set.held(wanted)
}

// variant is given, remembered. Values the service's checks refuse are given
// to no one: base is. No change makes such settings (trouble), but a program
// with other checks may have.
func (n *snapshot[C]) variant(key string) C {
	got := n.given(key)
	if n.set.check(&got) != nil {
		got = n.base
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.cached < maxVariants {
		if _, loaded := n.variants.LoadOrStore(key, &got); !loaded {
			n.cached++
		}
	}
	return got
}

// trouble is why a change of the flags named, which made n's settings, is not
// to be taken: the checks refuse them for someone, or one of the flags named
// is set to what it does not take.
func (n *snapshot[C]) trouble(flags []string) error {
	if n.refused != nil {
		return n.refused
	}
	for i, f := range n.set.fields {
		if err := n.problems[i]; err != nil && slices.Contains(flags, f.name) {
			return fmt.Errorf("%s: %w", f.name, err)
		}
	}
	if len(n.set.checks) == 0 {
		return nil
	}
	for key := range n.keys() {
		got := n.given(key)
		if err := n.set.check(&got); err != nil {
			var to []string
			for i, r := range n.ruled {
				if rule := key[i]; rule > 0 {
					to = append(to, n.set.fields[r.field].name+" "+text(r.value[rule-1]))
				}
			}
			return fmt.Errorf("for those with %s: %w", strings.Join(to, " and "), err)
		}
	}
	return nil
}

// keys is the combinations of rules that subjects may fall under: those of
// each subject a rule names, and every combination of shares, as each flag
// draws its own. Past maxVariants combinations of shares, it is each share
// alone.
func (n *snapshot[C]) keys() iter.Seq[string] {
	return func(yield func(string) bool) {
		key := make([]byte, len(n.ruled))
		draws := make([][]byte, len(n.ruled))
		count := 1
		for i, r := range n.ruled {
			for subject := range r.named {
				if named, _ := n.key(key[:0], subject); !yield(string(named)) {
					return
				}
			}
			draws[i] = r.drawn()
			if count <= maxVariants { // stop multiplying before it can overflow
				count *= len(draws[i])
			}
		}

		if count > maxVariants {
			clear(key)
			for i, rules := range draws {
				for _, rule := range rules {
					key[i] = rule
					if !yield(string(key)) {
						return
					}
				}
				key[i] = 0
			}
			return
		}

		// Each flag is a digit with as many choices as it has draws.
		// The last flag changes fastest.
		for index := range count {
			for i := len(draws) - 1; i >= 0; i-- {
				rules := draws[i]
				key[i] = rules[index%len(rules)]
				index /= len(rules)
			}
			if !yield(string(key)) {
				return
			}
		}
	}
}

// The shares of a percentage are the same on every node and in every
// version of this package: seedOf and percentile never change.

const (
	fnvOffset = 14695981039346656037
	fnvPrime  = 1099511628211
)

func fnv(h uint64, s string) uint64 {
	for i := range len(s) {
		h = (h ^ uint64(s[i])) * fnvPrime
	}
	return h
}

// seedOf has each flag draw its own share of the subjects.
func seedOf(set, flag string) uint64 { return fnv(fnv(fnvOffset, set)*fnvPrime, flag) * fnvPrime }

// percentile is where subject stands among all, from 0 to 100, for the flag
// of seed: FNV-1a, with SplitMix64's finalizer, as FNV's high bits alone are
// not even for short strings that differ little.
func percentile(seed uint64, subject string) float64 {
	h := fnv(seed, subject)
	h = (h ^ h>>30) * 0xbf58476d1ce4e5b9
	h = (h ^ h>>27) * 0x94d049bb133111eb
	h ^= h >> 31
	return float64(h>>11) / (1 << 53) * 100
}
