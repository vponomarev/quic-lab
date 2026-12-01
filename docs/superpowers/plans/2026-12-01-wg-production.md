# Production WG/AWG implementation plan

Goal: production-capable local multi-interface WG/AWG management with safe identity lifecycle, recoverable deployment, import preview/apply and verified Linux operation. No access to or migration of gate-de is requested.
Architecture: preserve existing legacy AWG and transit. New instances retain isolated namespaces and independent peer state. Introduce explicit creation, versioned state and complete AWG1/client export settings; static instance definitions remain compatible while panel lifecycle management uses a bounded privileged local control API. Root owns service/network operations; web process owns secret state. Network operations journal intent before mutation; installer prepares, verifies, commits or rolls back.
Execution: root handles Go state/import/panel; independent lifecycle agent owns Python network/installer and tests. No shared file edits. User explicitly authorized implementation, no additional design approval needed.

## Definition of Done
- [x] Missing/corrupt state never generates replacement keys. Explicit create/import rejects overwrite; bounded reads, schema validation, atomic durable writes.
- [x] AWG1 parameters, server/client keys, PSK, masks, endpoint/listen port, DNS/MTU/routes/keepalive survive supported import/export. Unsupported data fails with an actionable diagnostic; no silent defaults in migration.
- [x] Import preview has no side effects; apply binds to reviewed input, rejects conflicts, preserves disabled peers and produces a key-free summary. Fixtures cover both wg-easy and spcfox formats.
- [x] Namespace lifecycle survives interrupted setup/cleanup; install/update has preflight, readiness and rollback. Existing unrelated services/rules remain intact.
- [x] Panel offers explicit initialize/import, peer management and lifecycle controls without shell access; authenticated/CSRF-protected; no secrets in logs/list views. Failure of one instance does not hide others.
- [x] Linux tests cover ordinary kernel WG, AWG, overlapping addresses, revocation, restart, backup/restore, real systemd install/recovery and bounded load. Repeatable test entrypoint with exclusions explained.
- [x] Independent review addressed; documented limits, reproducible artifact and local commit. Production-ready claim only after evidence; report unmet conditions honestly.

## Tasks
1. State schema and explicit lifecycle: internal/vpninterface model/storage tests, worker preflight/status; regression missing state -> no creation.
2. Import/export: internal/vpninterface/import.go tests; deterministic preview + apply, CLI and panel integration.
3. Python lifecycle: write-ahead network journal, rollback installer, process readiness, failure-injection tests (delegated).
4. Panel/control: durable instance catalog, narrow local root control protocol, CRUD state and service status; legacy/static config compatibility and backups.
5. Verification/release: focused native Linux suites, real namespace/systemd tests, restore and load; docs and review.

## Review focus
Lost identity must be recoverable from backup rather than replaced; imports must not silently alter protocol; root helper must not accept arbitrary paths/commands; failure during update must not affect sibling services; UI must distinguish saved and applied state.

## Evidence and remaining operational issue
All implementation gates above are covered by docs/vpn-interfaces-verification.md and the final eight-check systemd transcript. Local commit records the complete feature. No real-data migration or rollout was performed. The user rebooted the test host; normal PID1/service status was verified and the remaining container removed. The incident is closed. Follow-up fixes reject wrong-owner CLI imports and remove privileged Docker acceptance; the VM-only harness guard is unit tested, while a fresh disposable-VM systemd run remains unperformed.
