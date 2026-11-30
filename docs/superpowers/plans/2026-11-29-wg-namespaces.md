# WG and isolated VPN interfaces implementation plan

Goal: add standard WireGuard alongside AWG, with independent namespaces supporting overlapping IPv4 pools, under the existing admin panel.
Architecture: preserve legacy AWG/transit; add named ingress instances, independent durable peer stores and a shared userspace worker in WG or AWG mode. Each new worker runs in a preconfigured Linux network namespace. A managed network helper creates veth, forwarding and NAT with distinct transit networks, so identical inner addresses never enter the host routing table.
Spec: owner-approved architecture and explicit implementation request in this chat (2026-11-29).
Execution: inline; user explicitly requested implementation. No production migration or deployment.

- [x] Test and implement validated instance configuration, key provisioning, separate peer stores, WG/AWG config exports and IPC generation.
- [x] Add worker that validates namespace before creating sockets/TUN, reconciles peers, and publishes status without private keys.
- [x] Add authenticated admin interface listing, create/disable peers, config and QR export.
- [x] Add network lifecycle helper and systemd template, package worker and helper.
- [x] Verify regressions, Linux build and live namespace/WG interoperability where test host permits; document exact limits.

Constraints: preserve legacy AWG and ql-exit0; no shared IP allocation across instances; same subnet permitted only in distinct namespaces; fail closed on invalid configuration; no private keys in status/UI listing/logs; no remote agents.
Review focus: namespace mismatch; conflicting transport subnets/ports; partial config writes; stale state after revoke; unauthenticated export.

## Implementation notes
- Reused clean active codex/server-exits checkout (9f175b7) rather than older dirty root checkout.
- Added independent standard-client connections; existing QUIC Lab user/device and legacy AWG logic remain intact.
- Network transport is explicit in admin config and installer; backups preserve keys plus worker projection. Shared installation gate blocks online restore.
- Linux focused and integration tests executed on debian13-root inside isolated network/mount namespaces. No production VPN changes.
- Broad go test ./... from Windows cannot execute Linux binaries and encounters existing desktop CGO/GL and artifacts/cell-map-restore-20261109 build issues. Focused Linux suites are the acceptance evidence.
