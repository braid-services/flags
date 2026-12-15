package flags

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode"

	flagsv1 "braid.services/flags/proto/braid/flags/v1"
)

// Set is the flags of one service, declared with Define: their names, types,
// defaults and rules. C is the struct the service reads them from.
type Set[C any] struct {
	name     string
	defaults C
	fields   []*field
	byName   map[string]int
	order    []int // the fields that need others, each after those it needs
	checks   []func(*C) error
}

// field is one flag: a field of C.
type field struct {
	name, help string
	index      []int // for reflect.Value.FieldByIndex
	typ        reflect.Type
	def        reflect.Value
	min, max   reflect.Value // if valid
	options    []reflect.Value
	needs      []need
}

// need is met while the field reads as one of values.
type need struct {
	field  int
	values []reflect.Value
}

// Define declares the flags of the service called name: every field of the
// struct C is one, and defaults is what each reads as until it is set.
//
//	type Config struct {
//		NewPricing   bool          `help:"Price orders with the new engine."`
//		PriceTimeout time.Duration `help:"How long to wait for a price."`
//		Loyalty      bool          `help:"Show the loyalty discount."`
//	}
//
//	var Flags = flags.Define("checkout", Config{
//		PriceTimeout: 2 * time.Second,
//	}, func(s *flags.Schema[Config], c *Config) {
//		s.Between(&c.PriceTimeout, 100*time.Millisecond, 10*time.Second)
//		s.Needs(&c.Loyalty, flags.On(&c.NewPricing))
//	})
//
// A field is a bool, a number, a string, a time.Duration, a type made of one
// of them, or a struct of such fields. PriceTimeout's name is price-timeout,
// and that of Max in a struct Retry retry.max. A `flag:"name"` tag gives a
// field another name, which keeps what it is set to when the field is
// renamed. A `help:"…"` tag says what it does.
//
// describe, which may be nil, says what the types cannot, naming a flag by
// the address of its field in c. Define panics if what is declared cannot
// hold, as a default out of its own bounds or flags that need each other
// cannot. It is meant for a package's variable, where any run of the program
// shows that.
func Define[C any](name string, defaults C, describe func(s *Schema[C], c *C)) *Set[C] {
	set := &Set[C]{name: name, defaults: defaults, byName: map[string]int{}}
	c := new(defaults)
	s := &Schema[C]{set: set, at: map[place]int{}}
	if name == "" {
		s.fail("a set needs a name")
	}
	if t := reflect.TypeFor[C](); t.Kind() != reflect.Struct {
		s.fail("%s is not a struct", t)
	} else {
		s.walk(reflect.ValueOf(c).Elem(), nil, "")
	}
	if describe != nil {
		describe(s, c)
	}
	s.sort()
	s.checkDefaults()
	if len(s.errs) > 0 {
		panic(fmt.Sprintf("flags: %s: %v", name, errors.Join(s.errs...)))
	}
	return set
}

// Name is the service's, as Define was given it.
func (s *Set[C]) Name() string { return s.name }

// Schema is what Define's describe says of the flags beyond their types.
type Schema[C any] struct {
	set  *Set[C]
	at   map[place]int // the fields, by where describe's c holds them
	errs []error
}

// place is where a field is. Its type tells a struct's first field from the
// struct.
type place struct {
	addr uintptr
	typ  reflect.Type
}

// number is what Between can bound, time.Duration among them.
type number interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 |
		~float32 | ~float64
}

// Between bounds a number or a duration: it is never set below lo or
// above hi.
func (s *Schema[C]) Between[T number](flag *T, lo, hi T) {
	if f := s.field(flag); f != nil {
		f.min, f.max = reflect.ValueOf(lo), reflect.ValueOf(hi)
	}
}

// OneOf lists the only values a flag takes.
func (s *Schema[C]) OneOf[T comparable](flag *T, values ...T) {
	if f := s.field(flag); f != nil {
		f.options = reflected(values)
	}
}

// Needs makes a flag read as its default for as long as one of needs is not
// met, whatever it is set to. What it is set to is kept, and read once they
// are all met. So a flag that others need can always be turned off at once,
// and takes them with it.
//
// A bool that needs another must be false by default.
func (s *Schema[C]) Needs[T comparable](flag *T, needs ...Need) {
	f := s.field(flag)
	if f == nil {
		return
	}
	if f.typ.Kind() == reflect.Bool && f.def.Bool() {
		s.fail("%s needs other flags, so it must be false by default", f.name)
	}
	for _, n := range needs {
		if i, ok := s.at[placeOf(n.flag)]; ok {
			f.needs = append(f.needs, need{field: i, values: n.values})
		} else {
			s.fail("%s needs something that is not a field of %T", f.name, s.set.defaults)
		}
	}
}

// Need is what one flag asks of another: On or Is.
type Need struct {
	flag   any // a pointer to its field
	values []reflect.Value
}

// On is met while flag is true.
func On(flag *bool) Need { return Is(flag, true) }

// Is is met while flag is one of values.
func Is[T comparable](flag *T, values ...T) Need { return Need{flag: flag, values: reflected(values)} }

// Check has check look at the whole of the flags before any change to them
// is taken, for what holds between several: that one bound is below
// another, say. It is asked about what is for no one in particular and about
// every combination that rules can give a subject, or, past 1,024
// combinations of percentages, about each of them alone. A change it returns
// an error for is refused with that error. check gets the flags as the
// service would read them, what Needs holds back held back, and only looks:
// it keeps nothing and changes nothing.
func (s *Schema[C]) Check(check func(c *C) error) {
	s.set.checks = append(s.set.checks, check)
}

func (s *Schema[C]) fail(format string, args ...any) {
	s.errs = append(s.errs, fmt.Errorf(format, args...))
}

func reflected[T any](values []T) []reflect.Value {
	vs := make([]reflect.Value, len(values))
	for i, v := range values {
		vs[i] = reflect.ValueOf(v)
	}
	return vs
}

func placeOf(pointer any) place {
	v := reflect.ValueOf(pointer)
	return place{v.Pointer(), v.Type().Elem()}
}

// field is the one at a pointer into describe's c.
func (s *Schema[C]) field(pointer any) *field {
	i, ok := s.at[placeOf(pointer)]
	if !ok {
		s.fail("a *%s given is not the address of a field of %T", placeOf(pointer).typ, s.set.defaults)
		return nil
	}
	return s.set.fields[i]
}

// walk adds the fields of v, a struct within C at index.
func (s *Schema[C]) walk(v reflect.Value, index []int, prefix string) {
	for i := range v.NumField() {
		sf := v.Type().Field(i)
		at := append(slices.Clone(index), i)
		name := sf.Tag.Get("flag")
		if name == "" {
			name = kebab(sf.Name)
		}
		name = prefix + name
		switch fv := v.Field(i); {
		case !sf.IsExported():
			s.fail("the field %s is not exported, so it cannot be a flag", sf.Name)
		case sf.Type.Kind() == reflect.Struct && sf.Anonymous && sf.Tag.Get("flag") == "":
			s.walk(fv, at, prefix)
		case sf.Type.Kind() == reflect.Struct:
			s.walk(fv, at, name+".")
		case kindOf(sf.Type) == "":
			s.fail("%s is a %s, which a flag cannot be", name, sf.Type)
		default:
			if _, taken := s.set.byName[name]; taken {
				s.fail("two flags are called %s", name)
			}
			s.at[placeOf(fv.Addr().Interface())] = len(s.set.fields)
			s.set.byName[name] = len(s.set.fields)
			s.set.fields = append(s.set.fields, &field{
				name: name, help: sf.Tag.Get("help"), index: at, typ: sf.Type,
				def: reflect.ValueOf(fv.Interface()), // a copy, as describe may change c
			})
		}
	}
}

// kebab is a Go field's name as a flag's: HTTPTimeout is http-timeout.
func kebab(name string) string {
	var b strings.Builder
	rs := []rune(name)
	for i, r := range rs {
		if unicode.IsUpper(r) && i > 0 &&
			(!unicode.IsUpper(rs[i-1]) || i+1 < len(rs) && unicode.IsLower(rs[i+1])) {
			b.WriteByte('-')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// sort puts the fields that need others in order, each after those it needs.
func (s *Schema[C]) sort() {
	const (
		visiting = iota + 1
		done
	)
	state := make([]int, len(s.set.fields))
	var visit func(i int, path []string)
	visit = func(i int, path []string) {
		f := s.set.fields[i]
		path = append(path, f.name)
		switch state[i] {
		case done:
			return
		case visiting:
			s.fail("flags need each other: %s", strings.Join(path[slices.Index(path, f.name):], " needs "))
			return
		}
		state[i] = visiting
		for _, n := range f.needs {
			visit(n.field, path)
		}
		state[i] = done
		if len(f.needs) > 0 {
			s.set.order = append(s.set.order, i)
		}
	}
	for i := range s.set.fields {
		visit(i, nil)
	}
}

// checkDefaults finds defaults that could not be set.
func (s *Schema[C]) checkDefaults() {
	for _, f := range s.set.fields {
		said := f.options
		if f.min.IsValid() {
			said = slices.Concat(said, []reflect.Value{f.min, f.max})
		}
		for _, v := range said {
			if err := travels(v); err != nil {
				s.fail("%s: %v", f.name, err)
			}
		}
		if err := f.validate(f.def); err != nil {
			s.fail("%s, its default, %v", f.name, err)
		}
		for _, n := range f.needs {
			other := s.set.fields[n.field]
			if len(n.values) == 0 {
				s.fail("%s needs %s but gives no values", f.name, other.name)
			}
			for _, v := range n.values {
				if err := other.validate(v); err != nil {
					s.fail("%s needs %s: %v", f.name, other.name, err)
				}
			}
		}
	}
	if len(s.errs) > 0 {
		return
	}
	if err := s.set.check(&s.set.defaults); err != nil {
		s.fail("the defaults: %v", err)
	}
}

// validate checks a Go value as if it had come over the wire.
func (f *field) validate(v reflect.Value) error {
	if err := travels(v); err != nil {
		return err
	}
	return f.allows(v)
}

// allows reports why v, of the field's type, is not a value it takes, if it
// is not.
func (f *field) allows(v reflect.Value) error {
	if f.min.IsValid() && (less(v, f.min) || less(f.max, v)) {
		return fmt.Errorf("%s is not between %s and %s", text(v), text(f.min), text(f.max))
	}
	if f.options != nil && !oneOf(v, f.options) {
		names := make([]string, len(f.options))
		for i, o := range f.options {
			names[i] = text(o)
		}
		return fmt.Errorf("%s is none of %s", text(v), strings.Join(names, ", "))
	}
	return nil
}

func oneOf(v reflect.Value, values []reflect.Value) bool {
	return slices.ContainsFunc(values, v.Equal)
}

// read is w as a value the field takes, if it is one.
func (f *field) read(w *flagsv1.Value) (reflect.Value, error) {
	v, err := decode(w, f.typ)
	if err == nil {
		err = f.allows(v)
	}
	return v, err
}

// in is the field in c.
func (f *field) in(c reflect.Value) reflect.Value { return c.FieldByIndex(f.index) }

// check is what the service's checks say of c. One that panics refuses it:
// it would otherwise end the process that keeps the node's flags up to date,
// each time that process starts.
func (s *Set[C]) check(c *C) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("a check panicked: %v", r)
		}
	}()
	for _, check := range s.checks {
		if err := check(c); err != nil {
			return err
		}
	}
	return nil
}
