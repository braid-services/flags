// Runs a shop of three nodes, shop, billing-1 and billing-2, in one program,
// and orders from it without end. Each second it says where the payments
// went. Change what the shop does with flagctl meanwhile.
//
//	go run ./example/shop
package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"os/signal"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"braid.services/actor"
	"braid.services/flags"
	"braid.services/flags/example/shop/checkout"
	flagsv1 "braid.services/flags/proto/braid/flags/v1"
	"braid.services/inspect"
	"braid.services/leader"
	"braid.services/proc"
	"braid.services/proc/procserver"
)

// inspectorAddr is where the node shop says what it runs, and takes changes.
const inspectorAddr = "127.0.0.1:7070"

var nodes = proc.StaticResolver{"shop": "127.0.0.1:7071", "billing-1": "127.0.0.1:7072", "billing-2": "127.0.0.1:7073"}

// cluster elects who keeps the flags. The store of each voter is in memory
// here: what is set is forgotten when the program ends.
var cluster = leader.Cluster{Name: "flags", Voters: []string{"billing-1", "billing-2", "shop"}}

func main() {
	log.SetFlags(0)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	in := inspect.New(
		inspect.AllowQueries(flags.ProcessLabel, &flagsv1.Describe{}), // to see the flags
		inspect.AllowCalls(flags.ProcessLabel, &flagsv1.Change{}),     // and to change them, and nothing else
		inspect.WithLogger(slog.New(slog.DiscardHandler)),
	)
	started := map[string]*proc.Node{}
	for name, addr := range nodes {
		lis, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		cfg := proc.Config{Name: name, Resolver: nodes, Admit: proc.AdmitAll, DialOptions: procserver.Plaintext, Logger: slog.New(slog.DiscardHandler)}
		if name == "shop" {
			cfg.Hooks = []proc.Hooks{in.Hooks()}
		}
		node, stop, err := procserver.Start(ctx, cfg, lis)
		if err != nil {
			return err
		}
		defer func() { _ = stop(context.Background()) }()
		if _, err := leader.Start(node, flags.Authority(cluster, leader.Memory())); err != nil {
			return err
		}
		started[name] = node
	}
	for _, name := range []string{"billing-1", "billing-2"} {
		if _, err := started[name].Spawn(actor.Run(&payments{}), proc.WithName("payments")); err != nil {
			return err
		}
	}

	shop := started["shop"]
	conf, err := checkout.Flags.Start(shop, cluster)
	if err != nil {
		return err
	}
	if err := conf.Ready(ctx); err != nil {
		return err
	}
	conf.OnChange(func(_, now checkout.Config) { fmt.Printf("for everyone now: %+v\n", now) })

	lis, err := net.Listen("tcp", inspectorAddr)
	if err != nil {
		return err
	}
	srv := grpc.NewServer()
	in.Register(srv, shop)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	order(ctx, &checkout.Checkout{From: shop, Conf: conf})
	return nil
}

// payments takes payments, each in some milliseconds.
type payments struct {
	actor.CallsOnly[*wrapperspb.DoubleValue]
	workers *actor.Workers
}

func (p *payments) Init(context.Context) error {
	p.workers = actor.NewWorkers(100)
	return nil
}

func (p *payments) HandleCall(ctx context.Context, _ *wrapperspb.DoubleValue) (proto.Message, error) {
	return nil, p.workers.ReplyLater(ctx, func(context.Context) (*emptypb.Empty, error) {
		time.Sleep(time.Duration(5+rand.IntN(20)) * time.Millisecond)
		return &emptypb.Empty{}, nil
	})
}

// order has 1,000 customers order something for 100, 200 of them a second,
// until ctx ends, and prints what became of it.
func order(ctx context.Context, co *checkout.Checkout) {
	var mu sync.Mutex
	var paid map[string]int
	var orders, cheaper, failed int
	reset := func() { paid, orders, cheaper, failed = map[string]int{}, 0, 0, 0 }
	reset()

	next, say := time.NewTicker(5*time.Millisecond), time.NewTicker(time.Second)
	defer next.Stop()
	defer say.Stop()
	for customer := 0; ; {
		select {
		case <-ctx.Done():
			return
		case <-next.C:
			customer = (customer + 1) % 1000
			go func() {
				r, err := co.Place(ctx, fmt.Sprintf("customer-%d", customer), 100)
				mu.Lock()
				defer mu.Unlock()
				orders++
				paid[r.Node]++
				if err != nil {
					failed++
				} else if r.Price < 100 {
					cheaper++
				}
			}()
		case <-say.C:
			mu.Lock()
			fmt.Printf("%3d orders: %3d paid on billing-1, %3d on billing-2, %3d with a discount, %3d failed\n",
				orders, paid["billing-1"], paid["billing-2"], cheaper, failed)
			reset()
			mu.Unlock()
		}
	}
}
