<p align="center"><img src="https://raw.githubusercontent.com/braid-services/.github/main/braid.svg" alt="" width="100%"></p>

# flags

[![CI](https://github.com/braid-services/flags/actions/workflows/ci.yml/badge.svg)](https://github.com/braid-services/flags/actions/workflows/ci.yml)

Settings of a [braid.services/proc](https://github.com/braid-services/proc)
service that change while it runs: feature flags, timeouts, limits, which
node to call. A service declares them as a Go struct and reads them as one.
A change reaches every node that runs the service, and no database is
needed: a [braid.services/leader](https://github.com/braid-services/leader)
singleton keeps what is set.

```sh
go get braid.services/flags
```

Go 1.27.1 or later, as for proc.

**Pre-1.0.** Until 1.0 a minor release may change the API and the wire;
[CHANGES.md](CHANGES.md) says what changed and how to move.

## Example

A set of one flag, changed for one user as a console would change it:

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"braid.services/flags"
	flagsv1 "braid.services/flags/proto/braid/flags/v1"
	"braid.services/leader"
	"braid.services/proc"
)

// Config is what a greeter reads for each request.
type Config struct {
	Greeting string `help:"The word a greeting begins with."`
}

var Flags = flags.Define("greeter", Config{Greeting: "hello"}, func(s *flags.Schema[Config], c *Config) {
	s.OneOf(&c.Greeting, "hello", "hi")
})

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	node, err := proc.NewNode(proc.Config{Name: "a"})
	if err != nil {
		return err
	}
	defer node.Stop(context.Background())

	// The authority keeps what every set is set to. Here node a is its only
	// voter, and keeps it in memory.
	cluster := leader.Cluster{Name: "flags", Voters: []string{"a"}}
	if _, err := leader.Start(node, flags.Authority(cluster, leader.Memory())); err != nil {
		return err
	}
	conf, err := Flags.Start(node, cluster)
	if err != nil {
		return err
	}
	if err := conf.Ready(ctx); err != nil {
		return err
	}

	// What a console does through the Inspector: greet ann with hi.
	set := proc.Named[*flagsv1.Change]("a", flags.ProcessName(Flags.Name()))
	_, err = set.Call[*flagsv1.Described](ctx, node, &flagsv1.Change{
		Edits: []*flagsv1.Edit{{Flag: "greeting", Rules: []*flagsv1.Rule{{
			Subjects: []string{"ann"},
			Value:    &flagsv1.Value{Kind: &flagsv1.Value_String_{String_: "hi"}},
		}}}},
		By:  "bob",
		Why: "try hi on ann",
	})
	if err != nil {
		return err
	}

	for _, user := range []string{"ann", "cy"} {
		cfg := conf.For(flags.WithSubject(ctx, user))
		fmt.Println(cfg.Greeting, user)
	}
	return nil
}
```

It prints `hi ann`, then `hello cy`. `Change` returns once the authority
holds the change and the node it asked has taken it, and the other nodes
that run the set hear of it after. In a cluster, the voters run
`flags.Authority` with a `leader.File` each, and every node that serves
the greeter runs `Flags.Start` with the same `Cluster`.

## Declaring

```go
package checkout

type Config struct {
	Billing        string        `help:"The node that takes the payments."`
	PaymentTimeout time.Duration `help:"How long to wait for a payment."`
	NewPricing     bool          `help:"Price orders with the new engine."`
	Loyalty        bool          `help:"Take a discount off the orders of members."`
}

var Flags = flags.Define("checkout", Config{
	Billing:        "billing-1",
	PaymentTimeout: time.Second,
}, func(s *flags.Schema[Config], c *Config) {
	s.OneOf(&c.Billing, "billing-1", "billing-2")
	s.Between(&c.PaymentTimeout, time.Millisecond, 5*time.Second)
	s.Needs(&c.Loyalty, flags.On(&c.NewPricing))
})
```

A flag is a bool, a number, a string, a `time.Duration`, or a type made of
one of them, and structs nest. Other flags are named by the address of their
field, so the compiler checks the names and the types of bounds, options and
needs. A mistake it cannot see, such as a default out of its bounds or flags
that need each other, panics as the program starts.

## Reading

```go
conf, err := checkout.Flags.Start(node, cluster)
…
cfg := conf.For(ctx) // a checkout.Config, for the user of the request
if cfg.NewPricing {
```

`For` returns the whole struct, so the values of one reading always agree. It
asks no other process: a reading takes 2 ns, or about 30 ns and no allocation
for a user whom a rule gives other values.

`flags.WithSubject(ctx, userID)` says whom a request is about, once, where
it comes in. It travels as proc's metadata, so every service the request
reaches, on any node, reads its flags for the same user.

A test needs no cluster:

```go
conf := checkout.Flags.Fixed(func(c *checkout.Config) { c.NewPricing = true })
```

## Flags that depend on each other

There are two kinds of dependency:

- **`Needs`** holds a flag at its default while another is not what it
  needs. What the flag is set to is kept, and is read again once the need is
  met. So `new-pricing` can always be turned off at once, and takes
  `loyalty` with it.
- **`Check`** sees the whole struct before a change is taken, and may refuse
  it. It is for what must hold between several flags, such as that all
  retries together take less than 10 seconds. It is asked about every
  combination of values that rules can give someone (past 1,024 combinations
  of percentages, about each of them alone). A change may edit
  several flags at once, and is taken whole or not at all.

Both are between the flags of one set. Services that must agree on a flag
share a set: any node can `Start` any set.

## Giving some users another value

A rule gives a value to the subjects it names, to a percentage of all the
others, or to both. The percentage picks the same subjects on every node,
and raising it keeps those it had. Each flag draws a share of its own.

Any flag can have rules, so moving users to a new node by steps takes a string
flag with the node's name, as `Billing` above.

## Keeping what is set

One process of the cluster, the authority, keeps what every set is set to.
[leader](https://github.com/braid-services/leader) runs it on one of its
voters, and replicates what it keeps to the others:

```go
cluster := leader.Cluster{Name: "flags", Voters: []string{"a", "b", "c"}}
_, err := leader.Start(node, flags.Authority(cluster, leader.File("flags.state")))
```

- A change is answered once a majority of the voters holds it. Then it is
  sent to each node that runs the set. A node also asks every 30 seconds, in
  case it missed one.
- While no authority can be reached, each node keeps the values it has. A
  node that starts then reads the defaults. `conf.Ready(ctx)` waits for the
  authority's answer, and fails if this version of the service refuses what
  is set.
- The authority knows no service's flags. The node that is asked for a change
  checks it. So the voters are not built with the services, and two versions of
  a service can run at once. Each skips what it does not understand, says so
  when described, and leaves it in place.

## Changing them from a console

On each node that runs a set, a process called `flags:checkout`, with the
label `flags.set`, answers two messages of
[`braid.flags.v1`](proto/braid/flags/v1/flags.proto):

- `Describe` returns every flag with its type, help, default, bounds,
  options, needs and value, what it is set to, who set it, when and why, and
  what holds it at its default.
- `Change` edits flags. Given the version the client last saw, it is refused
  if someone changed the set since.

A console reaches them through the node's
[Inspector](https://github.com/braid-services/inspect), and needs nothing of
the service's own code. The node allows it these two messages, and nothing
else:

```go
in := inspect.New(
	inspect.AllowQueries(flags.ProcessLabel, &flagsv1.Describe{}), // to see the flags
	inspect.AllowCalls(flags.ProcessLabel, &flagsv1.Change{}),     // and to change them
)
```

Each change keeps two names. `by` is what the client says, such as the person
at a console. `caller` is who called the Inspector, as its `WithCaller` tells,
or else the address the call came from. `flagctl` in [example](example) works
this way.

This needs [inspect v0.6.0](https://github.com/braid-services/inspect/releases/tag/v0.6.0) or later.

## Trying it

```sh
go run ./example/shop
```

It runs a shop of three nodes in one program, with 200 orders a second. In a
second terminal:

```sh
go run ./example/flagctl                                       # every flag
go run ./example/flagctl set -percent 10 billing=billing-2     # a tenth of the customers
go run ./example/flagctl set loyalty=true                      # held: needs new-pricing
go run ./example/flagctl set new-pricing=true                  # now both are on
go run ./example/flagctl set retry.max=5 payment-timeout=4s    # refused: the retries take too long
go run ./example/flagctl reset billing
```

## What is left open

- **Permission for one set.** A node that allows `Change` allows it for every
  set it runs. And a change is for the whole cluster, so one such node is
  enough to make it.
- **Who made a change.** `caller` is worth as much as the cluster is trusted,
  as any process of it can claim to be an Inspector.
- **History.** Each flag keeps only its last change. A console could keep
  the rest.
- **All voters lost.** If every voter loses its file, all flags go back to
  their defaults on every node.
- **During a change.** For a moment two nodes can read different versions, so
  a request that crosses them may see both.
- **Left out.** Lists, secrets, needs between sets, and values from the
  environment.

## How it is checked

The tests run clusters of five nodes in one program, three of them voters,
under the race detector. They kill leaders, take all voters away and bring
them back, with what they kept and without, and run two versions of a
service side by side. Shares are drawn for 100,000 subjects, and must be of
the right size, only grow, and differ from flag to flag. The Inspector's
test uses nothing but gRPC, as a console would. CI runs them, with the
linter, and checks that the generated code matches the `.proto`.

Locally:

```sh
go test -race ./...
golangci-lint run ./...
buf lint && buf generate # after editing the .proto
```

## Documentation

- The guide on braid.services:
  [feature flags](https://braid.services/docs/flags).
- [pkg.go.dev/braid.services/flags](https://pkg.go.dev/braid.services/flags):
  the API, each identifier with its contract.
- [docs/DESIGN.md](docs/DESIGN.md): how it works, step by step, why it is
  built this way, and what was left out.
- [proto/braid/flags/v1/flags.proto](proto/braid/flags/v1/flags.proto): the
  messages a console sends and what they answer.
- [CHANGES.md](CHANGES.md): what changed, release by release.

## License

MIT: see [LICENSE](LICENSE).
