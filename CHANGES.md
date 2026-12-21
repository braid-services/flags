# Changes

## v0.7.0 (2026-12-21)

The flags API and the format of saved settings are unchanged. Requires
actor, inspect and leader v0.7.0. Wait for the authority to confirm a
change before shutting it down.

Requires Go 1.27.5 and [proc v0.7.0](https://github.com/braid-services/proc/releases/tag/v0.7.0).
`Receive` now reports an exit before queued mail. To finish queued work,
ask the process to stop with a message rather than calling `Exit`.

```sh
go get braid.services/flags@v0.7.0
```

## v0.6.0 (2026-12-16)

First release. Declare a service's settings as a Go struct and read them
as one value. Change them while the service runs, for everyone or for a
percentage of users. Requires proc, actor, inspect and leader v0.6.0.

```sh
go get braid.services/flags@v0.6.0
```

### Added

- `Define` checks defaults, bounds and dependencies. `WithSubject` carries
  the subject of rollout rules across services in proc metadata.
- `Authority` replicates settings across leader voters. Nodes keep their
  last values while the authority is unavailable. A new node uses defaults
  until it receives its settings; use `Ready` to wait for them.
- `Describe` and `Change` let an Inspector client read a set and update it
  against the version it read. Permission to change flags applies to every
  set on that node, not just one set.
