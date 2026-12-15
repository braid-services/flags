package flags_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"braid.services/flags"
)

type single[T any] struct{ A T }

func TestDefineRefuses(t *testing.T) {
	type two struct{ A, B bool }
	type Embedded struct{ A bool }
	for name, tt := range map[string]struct {
		define func()
		want   string
	}{
		"no name":      {func() { flags.Define("", two{}, nil) }, "needs a name"},
		"no struct":    {func() { flags.Define("x", 1, nil) }, "int is not a struct"},
		"a type":       {func() { flags.Define("x", single[[]string]{}, nil) }, "a is a []string"},
		"not exported": {func() { flags.Define("x", struct{ a int }{}, nil) }, "the field a is not exported"},
		"one name": {func() {
			flags.Define("x", struct {
				A, B int `flag:"n"`
			}{}, nil)
		}, "two flags are called n"},
		"embedded name": {func() {
			flags.Define("x", struct {
				Embedded
				B bool `flag:"a"`
			}{}, nil)
		}, "two flags are called a"},
		"text":     {func() { flags.Define("x", single[string]{"\xff"}, nil) }, "not valid UTF-8"},
		"unsigned": {func() { flags.Define("x", single[uint64]{math.MaxUint64}, nil) }, "over 9223372036854775807"},
		"nan":      {func() { flags.Define("x", single[float64]{math.NaN()}, nil) }, "NaN does not fit"},
		"bounds": {func() {
			flags.Define("x", single[time.Duration]{time.Minute}, func(s *flags.Schema[single[time.Duration]], c *single[time.Duration]) {
				s.Between(&c.A, time.Second, 30*time.Second)
			})
		}, "a, its default, 1m0s is not between 1s and 30s"},
		"a bound": {func() {
			flags.Define("x", single[uint64]{1}, func(s *flags.Schema[single[uint64]], c *single[uint64]) { s.Between(&c.A, 1, math.MaxUint64) })
		}, "over 9223372036854775807"},
		"a need": {func() {
			flags.Define("x", struct {
				A string
				B bool
			}{}, func(s *flags.Schema[struct {
				A string
				B bool
			}], c *struct {
				A string
				B bool
			}) {
				s.Needs(&c.B, flags.Is(&c.A, "\xff"))
			})
		}, "not valid UTF-8"},
		"options": {func() {
			flags.Define("x", single[Engine]{}, func(s *flags.Schema[single[Engine]], c *single[Engine]) { s.OneOf(&c.A, Classic, Turbo) })
		}, "is none of classic, turbo"},
		"impossible need": {func() {
			flags.Define("checkout", defaults(), func(s *flags.Schema[Config], c *Config) {
				s.Needs(&c.Loyalty, flags.Is(&c.Engine, "typo"))
				s.OneOf(&c.Engine, Classic, Turbo)
			})
		}, "loyalty needs engine: typo is none of classic, turbo"},
		"empty need": {func() {
			flags.Define("x", two{}, func(s *flags.Schema[two], c *two) { s.Needs(&c.A, flags.Is(&c.B)) })
		}, "a needs b but gives no values"},
		"a circle": {func() {
			flags.Define("x", two{}, func(s *flags.Schema[two], c *two) {
				s.Needs(&c.A, flags.On(&c.B))
				s.Needs(&c.B, flags.On(&c.A))
			})
		}, "flags need each other: a needs b needs a"},
		"on by default": {func() {
			flags.Define("x", two{A: true}, func(s *flags.Schema[two], c *two) { s.Needs(&c.A, flags.On(&c.B)) })
		}, "a needs other flags, so it must be false by default"},
		"elsewhere": {func() {
			other := false
			flags.Define("x", two{}, func(s *flags.Schema[two], c *two) { s.OneOf(&other, true) })
		}, "a *bool given is not the address of a field"},
		"struct instead of first field": {func() {
			flags.Define("x", two{}, func(s *flags.Schema[two], c *two) { s.OneOf(c, two{}) })
		}, "is not the address of a field"},
		"needs elsewhere": {func() {
			other := false
			flags.Define("x", two{}, func(s *flags.Schema[two], c *two) { s.Needs(&c.A, flags.On(&other)) })
		}, "a needs something that is not a field"},
		"a check": {func() {
			flags.Define("x", two{}, func(s *flags.Schema[two], _ *two) { s.Check(func(*two) error { return errSlow }) })
		}, "the defaults: " + errSlow.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if got, _ := recover().(string); !strings.Contains(got, tt.want) {
					t.Errorf("panic %q, want one that says %q", got, tt.want)
				}
			}()
			tt.define()
		})
	}
}

func TestFixed(t *testing.T) {
	l := checkout.Fixed(func(c *Config) { c.NewPricing, c.PriceTimeout = true, time.Second })
	if c := l.For(t.Context()); !c.NewPricing || c.PriceTimeout != time.Second || c.Engine != Classic {
		t.Errorf("got %+v", c)
	}
	if err := l.Ready(t.Context()); err != nil {
		t.Error(err)
	}
	for want, edit := range map[string]func(*Config){
		"loyalty needs new-pricing and engine": func(c *Config) { c.Loyalty = true },
		"price-timeout: 1h0m0s is not":         func(c *Config) { c.PriceTimeout = time.Hour },
		errSlow.Error():                        func(c *Config) { c.Retry.Wait = time.Second },
		"NaN does not fit": func(c *Config) {
			c.NewPricing, c.Engine, c.Loyalty = true, Turbo, true
			c.Discount = math.NaN()
		},
		"not valid UTF-8": func(c *Config) { c.Engine = "\xff" },
	} {
		func() {
			defer func() {
				if got, _ := recover().(string); !strings.Contains(got, want) {
					t.Errorf("panic %q, want one that says %q", got, want)
				}
			}()
			checkout.Fixed(edit)
		}()
	}
}
