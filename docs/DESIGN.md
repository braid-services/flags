# Design

How flags works, from the moment someone changes a flag to the value a
service reads, and why each part is as it is. The [README](../README.md)
says how to use it. No knowledge of the code is needed to read this, and
each section names the file it is about.

- [The idea](#the-idea)
- [Words](#words)
- [Which processes run where](#which-processes-run-where)
- [How a change is made](#how-a-change-is-made)
- [From settings to a config](#from-settings-to-a-config)
- [Reading](#reading)
- [Flags that depend on each other](#flags-that-depend-on-each-other)
- [Rules and percentages](#rules-and-percentages)
- [The authority](#the-authority)
- [How a node keeps up](#how-a-node-keeps-up)
- [When something fails](#when-something-fails)
- [Two versions of a service at once](#two-versions-of-a-service-at-once)
- [A console](#a-console)
- [Other ways we did not take](#other-ways-we-did-not-take)
- [How it is checked](#how-it-is-checked)
- [What is left open](#what-is-left-open)

## The idea

Two things are wanted of a flag, and they pull apart:

- A service reads flags all the time, perhaps many for each request.
  Reading must be fast and must never fail.
- People change flags rarely, but a change must be checked, must not be lost,
  and must reach every node.

So flags keeps the two apart:

- **One process of the cluster keeps what the flags are set to.** Every
  change goes through it, so changes have one order, and "what is set now" has
  one answer. It is called the authority.
- **Each node holds a finished copy of the config.** The service reads that
  copy and nothing else. Reading asks no other process, and it goes on working
  when the authority cannot be reached.

The rest of this document is about how a change gets from the first to the
second.

## Words

| Word | Meaning |
|---|---|
| Set | All the flags of one service, declared together with `Define`. The examples here use a set called `checkout`. |
| Config | The service's own Go struct, one field for each flag. This is what the service reads. |
| Default | What a flag reads as while nobody has set it. It is in the service's code. |
| Setting | What people set one flag to: a value for everyone, rules for some, or both. It also says who set it, through whom, when and why. |
| Settings | Every setting of a set, with a version. A flag that nobody set is not in it. |
| Subject | Whom a request is about, usually a user's ID. |
| Rule | A value for some subjects only: those it names, a percentage of the others, or both. |
| Authority | The one process that keeps the settings of every set. |
| Snapshot | The finished copy on a node: the config under one version of the settings. |

## Which processes run where

```mermaid
flowchart LR
  client["console or flagctl"]
  subgraph node["each node that runs checkout"]
    agent["flags:checkout<br>describes the set, takes changes"]
    follower["follower<br>keeps the snapshot up to date"]
    snapshot[("snapshot")]
    service["the service's own code"]
  end
  subgraph voters["the voters"]
    authority["authority<br>on the voter that leads"]
    others["the other voters"]
  end
  client -- "Describe, Change" --> agent
  agent -- "Read, Put" --> authority
  authority -- "a copy of what is set" --> others
  authority -- "new settings" --> follower
  follower --> snapshot
  snapshot -- "Get, For" --> service
```

**The voters** are a few nodes, usually three, that run the authority
between them. [leader](https://github.com/braid-services/leader) elects one
of them, runs the authority there, and copies what it keeps to the others.
The voters may be nodes that run services, or nodes of their own
(`authority.go`).

**Each node that runs the service** gets three processes from `Start`
(`live.go`):

| Process | What it does |
|---|---|
| `flags:checkout` | Answers those who ask what the flags are, and takes their changes. |
| a follower | Finds the authority, and takes new settings from it. |
| a supervisor | Starts the two above, and starts them again if they fail. |

The first two are apart for a reason. Finding the authority can take
seconds while no voter leads. One process doing both could answer nobody
meanwhile, which is exactly when someone wants to ask a node what it reads.

The service's own code talks to none of them. It reads the snapshot.

## How a change is made

Someone sets `loyalty` to `true` for everyone:

```mermaid
sequenceDiagram
  autonumber
  participant C as client
  participant P as flags:checkout on a node
  participant A as authority
  participant V as other voters
  participant F as follower on each node
  C->>P: Change: loyalty = true
  P->>A: Read: what is set now?
  A-->>P: the settings, version 7
  P->>P: edit, check
  P->>A: Put: these settings, if still version 7
  A->>V: keep version 8
  V-->>A: a majority has it
  A-->>P: version 8
  P-->>C: the set, as this node now reads it
  A->>F: version 8
```

The numbers here are those of the diagram.

- **1: the client asks any node that runs the service.** A `Change` holds one
  edit or more, who makes it, and why. An edit says everything its flag is to
  be set to, so it never adds to something the client did not know of.
- **2, 3: the node asks the authority what is set.** The node's own snapshot
  may be a change behind.
- **4: the node checks the change.** Only a node can, as only the service's
  code knows its flags. It makes the edits on a copy. Then it looks at each
  flag's type, bounds and options, at the rules, and at what the service's own
  `Check` says of the result.
- **5: the node sends the result, with the version it started from.** If the
  set has another version by now, someone was faster, and the authority
  refuses. The node then starts again at 2 with the newer settings, so two
  people who change different flags at once both succeed.
- **6, 7, 8: a majority of the voters saves the change**, and only then does
  the authority answer. From here on, a crash of any one of three voters
  cannot lose it.
- **9: the client gets its answer.** The node took the new settings from the
  authority's answer already, so the client sees its own change in it.
- **10: every node that runs the set gets the new settings**, and makes a new
  snapshot of them.

**Changing only what you have seen.** A client may say in its `Change` which
version it last saw. If the set has another version by then, the node does not
start again. It answers `ErrChanged`, and the client can look at what
is new first. A page that someone has had open for an hour needs this.

**When it goes wrong.** A change is made whole or not at all. An error at 2, 3
or 4 says that nothing changed, and so does `ErrChanged`. If the link breaks
or the leader changes between 5 and 8, the error cannot say whether the change
was made. The caller has to read the set again.

**How long it takes.** Measured on a laptop, with every node in one program: a
change is answered in 0.2 ms with the voters' state in memory, and in 24 ms
with it in files, nearly all of it waiting for the disks. Another node reads
the new value within 0.1 ms of that answer. A real network adds its own
delay to each step.

## From settings to a config

A follower that gets new settings works out what the service should read
(`resolve.go`). It does so in five steps, in this order.

Take these four flags, with their defaults, and one dependency after the
other: `loyalty` needs `new-pricing`, and `discount` needs `loyalty`.

| Flag | Default | What people set |
|---|---|---|
| `billing` | `billing-1` | `billing-2` for 10% of the subjects |
| `new-pricing` | `false` | `true` for ann |
| `loyalty` | `false` | `true` for everyone |
| `discount` | `10` | `25` for everyone |

| Step | For no one in particular | For ann |
|---|---|---|
| 1. Start from the defaults | `billing-1`, `false`, `false`, `10` | the same |
| 2. Put in what is set for everyone | `billing-1`, `false`, `true`, `25` | the same |
| 3. Put in the values of the rules that match | no rules apply | `billing-1`, **`true`**, `true`, `25` |
| 4. Put back flags whose needs are not met | `billing-1`, `false`, **`false`**, **`10`** | nothing to put back |
| 5. Ask the service's `Check` | accepted | accepted |

So `loyalty` is set to `true` for everyone, and only ann gets it, as
`new-pricing` is on for ann alone. ann is not among the 10%, so ann's
payments still go to `billing-1`.

Steps 1, 2, 4 and 5 for no one in particular are done once, when the settings
arrive. Step 3 depends on the subject, so it waits until someone asks.

**What a node does not accept.** A setting may be wrong for this node's
version of the service ([below](#two-versions-of-a-service-at-once)):

- One flag's setting is wrong, such as a value out of its bounds. That flag
  reads as its default, and the others are not affected.
- The service's `Check` refuses the result. Then no part of these settings is
  used, and the flags stay as they were. `Check` does not say which of them is
  at fault, and the ones before are known to work.

Both are logged, and shown to whoever asks the node what it reads.

## Reading

`conf.Get()` and `conf.For(ctx)` return the config by value (`live.go`).
Neither sends a message.

- `Get` loads one pointer and copies the struct: 2 ns.
- `For` takes the subject from `ctx`. It works out which rule of each flag
  that has rules the subject falls under. If it is none, the answer is the same
  as that of `Get`. Otherwise it looks up the config for that combination of
  rules: 29 ns with one such flag, and no allocation.

A combination's config is made the first time someone falls under it, which
takes a lock for a moment, and then kept. There are few of them, as they are
combinations of rules and not of users: ten thousand users under one rule
share one. A snapshot keeps 1,024 at most, and works out any other each time.

Two things follow from handing out the whole struct:

- **The values agree with each other.** They are of one version of the
  settings. Code that calls `For` once at the start of a piece of work
  cannot see a change halfway through it.
- **Nobody can change them for others.** The caller has a copy of its own.

When new settings arrive, the follower builds a new snapshot beside the old
one, then swaps the pointer. A reader gets the old one or the new one, and
never a mix.

## Flags that depend on each other

There are two kinds of dependency, because there are two different
questions.

| | `Needs` | `Check` |
|---|---|---|
| The question | Does this flag mean anything while that one is off? | May these values be used together at all? |
| Example | The loyalty discount needs the new pricing engine. | All retries together must take less than 10 seconds. |
| When it acts | On every reading | Before a change is made |
| What it does | The flag reads as its default until its needs are met. | The change is refused, with the reason. |

### Needs

A flag whose needs are not met reads as its default, and what it is set to
is kept. When the need is met again, the flag reads as what it is set to,
and nobody has to remember what that was.

We could have refused to set `loyalty` while `new-pricing` is off, or to turn
`new-pricing` off while `loyalty` is on. The second would be dangerous. In
an incident, one person must be able to turn a feature off at once, without
first finding everything that was built on it. With `Needs`, turning off
`new-pricing` always works, and takes `loyalty` and `discount` with it.

The details (`define.go`):

- Needs may form a chain, as `discount`, `loyalty` and `new-pricing` do. They
  are worked out from the far end, so that each flag sees what the one it
  needs really reads as.
- A circle has no far end. `Define` finds it and panics, so the program
  does not start.
- A bool that needs another must be `false` by default. Otherwise it would
  read as `true` just when its need is not met.
- A need can ask for a value too, as in `flags.Is(&c.Engine, Turbo)`.

### Check

`Check` is a function of the service's that gets the whole config and may
return an error. It sees values that were already through `Needs`, so it
judges what the service would really read.

Rules make this harder than it looks. Suppose ann has `retry.max` 5 from one
rule, and `payment-timeout` 4s from another. Each is fine alone, and together
they break the 10 second limit. So before a change is made, `Check` is asked
about every combination that can happen:

- what is for no one in particular;
- for each subject that a rule names, the values that subject would get;
- every combination of percentages, as each flag picks its users
  independently, so any two can meet in one user.

If there are more than 1,024 combinations of percentages, each percentage is
checked alone instead. A combination that slips through is caught on reading:
that user gets the values that are for no one in particular, which are known
to be good.

A `Check` that panics counts as one that refuses.

### Why only within one set

A set changes as a whole and has one version, so its flags can always be read
and checked together. Two sets have two versions, and a need between them
would compare values of different moments. Services that must agree on a flag
share a set instead. A set is a variable in a Go package, so any service can
import it, and any node can `Start` it.

## Rules and percentages

A subject gets the value of the rule that names it. If no rule does, its
percentage decides (`resolve.go`).

**There is no list of who is in the 10%.** The name of the set, the name of
the flag and the subject are hashed into a number from 0 to 100. The subject is
in if its number is below the percentage. These are the real numbers for the
flag `billing` of `checkout`:

| Subject | Number | At 10% | At 20% | At 25% | At 50% |
|---|---|---|---|---|---|
| `user-6` | 10.81 | no | yes | yes | yes |
| `user-8` | 20.04 | no | no | yes | yes |
| `user-5` | 40.66 | no | no | no | yes |
| `user-1` | 76.03 | no | no | no | no |

This is why:

- **Nothing is stored or sent** for each user.
- **Every node gives the same answer** without asking another.
- **A user who is in stays in** when the percentage is raised, as their number
  does not change.
- **Each flag picks users of its own.** The flag's name is part of the hash:
  `user-5` is at 40.66 for `billing` and at 6.45 for `new-pricing`. Without
  it, the same few users would be first to get every new feature.

The hash must never change, as every user would then be drawn anew, and
nodes with different versions of this package would disagree. A test holds it
to numbers worked out by another program.

**Several rules of one flag** lie end to end on the same line. With 10% for A
and then 20% for B, A has the numbers from 0 to 10, and B those from 10 to 30.
Their percentages may add up to 100 at most. One thing follows that may
surprise. Raising A to 15% moves the users from 10 to 15 from B to A, and B
moves along to 15 to 35. Raising the last rule moves nobody who has a value
already.

**The subject travels with the request.** `WithSubject` puts it in proc's
metadata, which goes with every message and call made for that request, to any
node. It is set once, where the request comes in. Every service on the way
then reads its flags for the same user. It may be seen in traces on the way
too, so it should be an ID, and not a name or an email address.

## The authority

The authority is a singleton of leader, so one runs at a time, on the voter
that leads (`authority.go`).

**Why not a database?** What is kept is small, changes rarely, and must
survive a crash. leader does that with nothing to run beside the program.
Each voter keeps a copy in a file, and a change counts once a majority has it.

**It knows no service's flags.** To the authority, settings are names and
values. Everything that takes knowledge of a service is done by a node that
runs it. That brings three things:

- The voters need not be rebuilt when a service adds a flag, or even when a
  new service comes.
- Two versions of a service can run at once, each with its own idea of the
  flags.
- The authority stays small, and there is little in it that can break.

The price is that the authority trusts the nodes. One that sends it nonsense
has that stored, and the other nodes then do not take it.

**What it keeps is one message** with the settings of every set. leader sends
the whole of it to each voter at every change, so it may be 1 MiB at most. A
change that would pass that is refused.

### Versions

A version has two parts:

- **A number** that grows by one with each change of the set. A node takes
  settings only if their number is higher than the one it has. So a message
  that comes late or twice does no harm.
- **An origin**, a random text made when the authority first starts with
  nothing to go on from. All voters could lose their files, and numbers would
  then start again at 0. A node at version 12 would ignore all that came
  after. With another origin it knows that this is a new history, and
  follows it.

The origin is saved by a majority before any node hears of it. During a change
of leader, two authorities can run for a moment. As both have the same
origin, a node can still tell which of their settings are newer.

## How a node keeps up

A follower repeats two steps for as long as it runs (`live.go`):

1. **Ask.** It finds the authority through leader and sends `Follow`. The
   answer holds the settings as they are now. The authority remembers the
   follower, and the follower watches the authority with a monitor.
2. **Listen.** It takes each new version the authority sends. After 30
   seconds, or as soon as the authority is gone, it asks again.

This covers all the ways to fall behind:

| What happened | How the node catches up |
|---|---|
| It just started | The answer to `Follow` is all that is set. |
| A message was lost | It asks again within 30 seconds. |
| The leader moved to another voter | Its monitor tells it that the old one is gone, and asking finds the new one. |
| No voter leads | It asks until one does. Each try takes 10 seconds at most, with a quarter of a second between two. |

**Why not [pubsub](https://github.com/braid-services/pubsub)?** It is for many
subscribers on a node, and gives latecomers the last few events. Here one
process on each node listens, and it needs the latest state, not the last
events. A topic also comes back empty when its process is started again, so a
node would have to ask the authority anyway.

## When something fails

Reading works in every row of this table.

| What fails | What the nodes read | Can flags be changed? |
|---|---|---|
| A voter that does not lead | The same as before | Yes |
| The voter that leads | The same as before. No change that was answered is lost. | Yes, once another voter leads. By default one stands for election 150 to 300 ms after it last heard from the leader. |
| Most of the voters | The same as before | No, until a majority is back |
| A node is cut off from the voters | The same as before, however old. Once it notices, `Describe` says that it is not following. | Not through that node |
| A node starts while no authority can be reached | The defaults, until one answers | No |
| The files of every voter are lost | The defaults, on every node, once the authority is back | Yes, from nothing |
| The program that asked for a change | The old value or the new one, the same on every node | Yes |

**`Ready`** is for the fifth row. A service for which the defaults are not
safe waits for it before it takes requests. It also fails if this version of
the service refuses what is set, as then the defaults are in use though
people had set something else.

## Two versions of a service at once

During a deploy, old and new versions of a service run side by side, and
their flags may differ. Each node works with what it understands of the same
settings:

| The difference | What a node does |
|---|---|
| The other version has a flag that this one has not | Ignores it, and lists it as unknown. A change made through this node leaves it as it is. |
| A flag changed its type | Reads its own default for that flag, and says why. |
| This version has tighter bounds, and the value is out of them | The same |
| This version's `Check` refuses the settings as a whole | Keeps the flags it had. A node that just started has none, so it uses the defaults, and `Ready` fails. |

The last row is worth a second look. A new version with a stricter `Check`
would come up with every flag at its default, so something turned off in an
incident could come back on. A program that stops when `Ready` fails stops
that deploy at its first node.

A flag's name comes from its field. To rename the field and keep what the flag
is set to, give the field a tag with the old name: `flag:"old-name"`.

## A console

`flags:checkout` takes two messages from anyone who may call it:

- **`Describe`** returns everything a page about the set needs. For each flag
  that is its type, help, default, bounds, options, needs, value and setting,
  and why it reads otherwise than it is set.
- **`Change`** is [described above](#how-a-change-is-made).

The set describes itself, so a console needs none of the service's code, and
can show and check a flag it has never seen.

A console reaches the process through the node's
[Inspector](https://github.com/braid-services/inspect):

1. It asks for the processes with the label `flags.set`. These are the sets the
   node runs.
2. It sends each a `Describe`, as a **query**. The node neither logs a query
   nor shows it as an event, so a page can ask as often as it likes.
3. It sends a `Change` as a **call**. The node logs each call, with who made it.

An Inspector allows neither until the service names the messages:
`AllowQueries` for `Describe`, and `AllowCalls` for `Change`. A console that is
allowed these two can do nothing else to the node's processes. One that may
only look gets the first alone. `example/flagctl` does all of this, and a test
does it as a console would.

**Who made a change** is kept as two names, because they answer different
questions:

| Name | Who says so | Example |
|---|---|---|
| `by` | The client, in the `Change` | `ann` |
| `caller` | The Inspector, from what it knows of the connection | `console.example.com` |

The client can write anything in `by`. But a console often serves many people
over one connection of its own, and then only the console knows which of them
it was. So neither name replaces the other. The Inspector puts the caller into
the metadata of the message, where the process finds it. A change that came
through no Inspector, such as one by the service's own code, has no caller.

## Other ways we did not take

**Declaring flags in protobuf**, as braid's services are. A console would
get the types for free. But proto3 has no defaults of one's own and no bounds,
so they would be texts in options. The compiler could check neither them nor
the names in a need. A Go struct has both checked, and reads better:
`cfg.NewPricing`.

**Names as strings**, as in `flags.Bool("new-pricing")`. A typo is then a
flag that is never set. Here `Define` gives the service's function a pointer to
a config, and a flag is named by the address of its field: `&c.NewPricing`.
The compiler knows the field and its type, so it also refuses a bound of
another type. `Define` finds the field from its address (`define.go`).

**Asking the authority on each reading.** A change would be seen at once
everywhere. But each reading would cost a trip over the network, and no
service would run without the authority.

**Tracking who was given which value**, for A/B tests. Picking a value for a
user is the small part of one. The rest is measuring what users then did, for
which teams have tools already.

## How it is checked

- The tests run clusters of five nodes in one program, three of them voters
  (proc's `proctest`). They kill leaders, take all voters away and bring them
  back, with what they kept and without, and run two versions of a service side
  by side. They run under the race detector.
- Shares are drawn for 100,000 subjects, and must be of the right size, only
  grow, and differ from flag to flag.
- The Inspector's test uses nothing but gRPC, as a console would.
- While this was written, 24 bugs were put into a copy of the code one at a
  time, to see whether a test fails. One is not caught: an authority that never
  forgets a node that left, which only costs it a little memory.

Missing, beside the other modules of braid: a list of invariants, a script
that puts those bugs back, a fuzzer and CI.

## What is left open

1. **Permission for one set.** A node that allows `Change` allows it for every
   set it runs, as all their processes have the same label. And a change is for
   the whole cluster, so one such node is enough to make it.
2. **Who made a change.** Any process of the cluster can put a caller into the
   metadata of a `Change`, as an Inspector does. So `caller` is worth as much
   as the cluster is trusted.
3. **History.** A flag keeps its last change only. A console could keep the
   rest.
4. **Every voter's file lost.** All flags go back to their defaults, on every
   node at once. Nodes still know what was set, and could offer it to a
   new authority. Doing that by itself could also bring back something
   that was meant to be gone.
5. **A request across nodes during a change.** One node may have the new
   version a moment before another, so one request can meet both. The first
   node could pass on what it read in the metadata.
6. **Kinds of values.** There are no lists. Secrets do not belong here: they
   would be shown to everyone who may see the flags.
7. **Values from the environment.** A service that takes a default from an
   environment variable has to do so itself, in the defaults it gives
   `Define`.
