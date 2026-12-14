package checkout

import (
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"braid.services/proc"
	"braid.services/proc/proctest"
)

// A test says what the flags are. It needs no authority, and no cluster but
// the one its own code does.
func TestLoyalCustomersPayLess(t *testing.T) {
	c := proctest.New(t, "shop", "billing-2")
	_, err := c.Node("billing-2").Spawn(func(p *proc.Process[*wrapperspb.DoubleValue]) error {
		for {
			m, err := p.Receive()
			if err != nil {
				return err
			}
			var paid proto.Message = &emptypb.Empty{}
			if err := m.Reply(paid, nil); err != nil {
				return err
			}
		}
	}, proc.WithName("payments"))
	if err != nil {
		t.Fatal(err)
	}

	co := Checkout{From: c.Node("shop"), Conf: Flags.Fixed(func(c *Config) {
		c.Billing = "billing-2"
		c.NewPricing, c.Loyalty, c.Discount = true, true, 25
	})}
	r, err := co.Place(t.Context(), "ann", 100)
	if err != nil || r != (Receipt{Node: "billing-2", Price: 75}) {
		t.Errorf("got %+v, %v", r, err)
	}
}
