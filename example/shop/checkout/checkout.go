// Package checkout takes orders. What it can be told while it runs is in
// Config.
package checkout

import (
	"context"
	"errors"
	"time"

	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"braid.services/flags"
	"braid.services/proc"
)

// Config is what the checkout can be told while it runs.
type Config struct {
	Billing        string        `help:"The node that takes the payments."`
	PaymentTimeout time.Duration `help:"How long to wait for a payment."`
	Retry          struct {
		Max  int           `help:"How often to try a payment again."`
		Wait time.Duration `help:"How long to wait before that."`
	}
	NewPricing bool    `help:"Price orders with the new engine."`
	Loyalty    bool    `help:"Take a discount off the orders of members."`
	Discount   float64 `help:"How much that is, in percent."`
}

// Flags declares them.
var Flags = flags.Define("checkout", defaults(), func(s *flags.Schema[Config], c *Config) {
	s.OneOf(&c.Billing, "billing-1", "billing-2")
	s.Between(&c.PaymentTimeout, time.Millisecond, 5*time.Second)
	s.Between(&c.Retry.Max, 0, 5)
	s.Between(&c.Retry.Wait, 0, 5*time.Second)
	s.Between(&c.Discount, 0, 50)
	s.Needs(&c.Loyalty, flags.On(&c.NewPricing)) // the old engine knows no discounts
	s.Needs(&c.Discount, flags.On(&c.Loyalty))
	s.Check(func(c *Config) error {
		if time.Duration(c.Retry.Max)*(c.PaymentTimeout+c.Retry.Wait) > 10*time.Second {
			return errors.New("a customer would wait over 10s for the retries")
		}
		return nil
	})
})

func defaults() Config {
	c := Config{Billing: "billing-1", PaymentTimeout: time.Second, Discount: 10}
	c.Retry.Max, c.Retry.Wait = 1, 50*time.Millisecond
	return c
}

// Checkout takes orders.
type Checkout struct {
	From proc.Caller
	Conf *flags.Live[Config]
}

// Receipt is an order that was paid.
type Receipt struct {
	Node  string // that took the payment
	Price float64
}

// Place takes an order of customer for price.
func (co *Checkout) Place(ctx context.Context, customer string, price float64) (Receipt, error) {
	ctx = flags.WithSubject(ctx, customer)
	conf := co.Conf.For(ctx) // one reading for the whole order
	if conf.Loyalty {
		price *= 1 - conf.Discount/100
	}
	var err error
	for try := range 1 + conf.Retry.Max {
		if try > 0 {
			time.Sleep(conf.Retry.Wait)
		}
		if err = co.pay(ctx, conf, price); err == nil {
			return Receipt{Node: conf.Billing, Price: price}, nil
		}
	}
	return Receipt{}, err
}

func (co *Checkout) pay(ctx context.Context, conf Config, price float64) error {
	ctx, cancel := context.WithTimeout(ctx, conf.PaymentTimeout)
	defer cancel()
	_, err := proc.Named[*wrapperspb.DoubleValue](conf.Billing, "payments").Call[*emptypb.Empty](ctx, co.From, wrapperspb.Double(price))
	return err
}
