// Package flags gives a service of braid.services/proc settings that change
// while it runs: feature flags, timeouts, limits, which node to call. A
// service declares them as a Go struct and reads them as one, and a change
// reaches every node that runs it.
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
// One process of the cluster, the authority, keeps what they are set to. The
// voters run it, on whichever of them leads (braid.services/leader), so it
// needs no database:
//
//	cluster := leader.Cluster{Name: "flags", Voters: []string{"a", "b", "c"}}
//	_, err := leader.Start(node, flags.Authority(cluster, leader.File("flags.state")))
//
// Each node that runs the service follows it:
//
//	conf, err := checkout.Flags.Start(node, cluster)
//	…
//	cfg := conf.For(ctx) // in a handler: a checkout.Config, for the user of the request
//	if cfg.NewPricing {
//
// A rule gives some users, or a share of them, a value of their own. Whom a
// request is about is said once, with WithSubject, where it comes in, and
// goes with every message and call made for it, so each service on the way
// reads its flags for the same user.
//
// On each node that runs a set, a process named ProcessName of it answers
// braid.flags.v1's Describe, with every flag's type, bounds, needs and value,
// and Change. Anything that can call a process can be where flags are
// changed, braid.services/inspect's Inspector among them.
package flags
