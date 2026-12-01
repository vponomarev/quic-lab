# WG/AWG validation — 2026-12-01

Scope: local multi-interface WireGuard / AmneziaWG 1 with overlapping IPv4 pools, legacy JSON import and admin lifecycle. Synthetic keys only. No gate-de access, data import or production rollout was performed.

## Automated checks

- Linux amd64 executable test suites: `internal/vpninterface`, `internal/admin`, `internal/awgserver`, `internal/backup`, `cmd/server` passed. Live tests are opt-in and were also run separately.
- `go vet` passed for these affected server packages and both new commands.
- Python network (6), lifecycle (13) and control (11) boundary/fault-injection tests passed on Linux. FIFO/symlink readiness and umask coverage are Linux-specific; Windows skips two cases.
- Both Linux amd64 and arm64 server archives build using `scripts/build-server-release.py`; runtime acceptance is amd64 only.
- Regression checks include no keys generated on GET/missing state, exclusive create, malformed/case-aliased legacy JSON, embedded client IDs, expanded state size, no preview key disclosure or durable writes, digest/replay/CSRF checks, preserved server forwarding ACL and dynamic catalog backup consistency.

## Real Linux networking

Tests run with private mount/network namespaces and private `/run/netns` and `/run/quic-lab-vpn`, separate from the host's running installation.

`TestLiveOverlappingNamespaces` covers simultaneous WG/AWG with identical inner addresses, kernel WireGuard through public UDP DNAT, TCP echo, unique source NAT, no inner subnet route on host, incorrect namespace rejection and resource cleanup.

`TestLiveBoundedLoad` runs 12 peers per protocol (24 total), concurrent TCP and UDP echo, and a 30-second bounded stability window. The final completed run recorded 3,482 AWG/TCP, 3,524 AWG/UDP, 3,484 WG/TCP and 3,527 WG/UDP echoes with no assertion failures (50.80 seconds including lifecycle checks). It then verifies revoked peers cannot send TCP/UDP while active peers still can, restarts workers and reconnects using the original keys/configs. This is a functional stability check, not a capacity or throughput guarantee.

## Real systemd

`scripts/test-vpn-systemd.py` runs in a disposable Debian 13 Docker container with its own network/PID/cgroup namespaces and no host bind mounts or published ports. The container needs shared propagation on its private `/run` tmpfs so systemd credentials reach services. Production units are not weakened for testing.

Observed passing acceptance steps:

- WG/AWG workers using the shared DynamicUser state directory.
- Bad binary refused before changing either active worker.
- Readiness timeout rolls back config, units and immutable release; sibling PID stays unchanged.
- Independent restart, namespace/veth/firewall cleanup and journal removal.
- Existing legacy egress DROP remains effective for traffic from the new namespace; removing that DROP permits the same probe (negative/positive control).
- Broker socket rejects wrong kernel UID and mismatched catalog settings.
- Apply through the sandboxed broker recovers an inactive service's stale network journal via the fixed transient installer unit; Stop cleans only that instance.
- Restrictive umask does not make installed release directories inaccessible to the DynamicUser worker.

A second Docker container launch stalled in the host's runtime; only test-owned resources were cleaned. It did not require host Docker/systemd restart. Acceptance was continued in the working isolated container. The reusable runner now bounds subprocess timeouts and reports the specific test container if cleanup times out.

## Review and limits

Independent source review findings were fixed and rechecked: bundled worker installation, sandboxed recovery permissions, forwarding rule order, preserved server policy on client-setting edits, expanded-state size checks before catalog publication, safe root readiness reads, exact JSON field names, and authentication before multipart parsing.

The full repository-wide `go test ./...` is not a reported passing gate: this checkout includes unrelated desktop/platform and artifacts fixture packages. The affected Linux server suites above are the verified gate. ARM64 runtime, long-duration soak, arbitrary distribution/firewall combinations and physical power-loss testing are outside this evidence. Supported functional limits and recovery steps are in [vpn-interfaces.md](vpn-interfaces.md).

## Test-host cleanup incident (resolved after user reboot)

After the final passing acceptance run, Docker could not finish removing `quic-lab-systemd-acceptance` (container ID `e29f13ba76bbcf33593792ee0573efebbcf1da78fa62383885e18cdeea8a3a14`) on `debian13-root` / 192.168.5.214. Its agetty PID 2418077 is in uninterruptible sleep at `drm_modeset_lock`; container init PID 2417958 waits for PID-namespace teardown. Host PID 1 was observed in `console_lock`. The pre-test PID1 state was not recorded, so causation is not established.

The VPN units and their owned network resources were stopped/cleaned by the passing harness before container removal. The user subsequently rebooted the host. A follow-up check confirmed normal PID1 sleep, no uninterruptible processes or failed units, and active quic-lab, Docker and k3s. The exited test container was then removed successfully. Cleanup is resolved; no further shared-host kernel/network tests were run. Logs are retained in the task workspace (`vpn-systemd-final.log`, `vpn-systemd-cleanup.log`) and `/tmp/quic-lab-systemd-acceptance/` on the test host. The Docker launcher has now been removed entirely. The acceptance harness requires an explicitly marked disposable VM and rejects containers. Do not treat privileged Docker as a security boundary.

## Follow-up hardening

CLI import tests reproduced the wrong-owner case: root could create private state inside a service-owned destination. Linux tests now confirm rejection before writing both for an existing destination and a missing child directory, successful preview/apply under the correct owner, digest mismatch rejection and no-overwrite behavior.

Four non-mutating harness guard tests cover removal of the Docker launcher, refusal without a marker, refusal inside containers/on bare metal, and read-only detection of a marked VM. The new VM-only acceptance path has not yet been run on a newly provisioned disposable VM; historical systemd acceptance above must not be read as a new VM test run.
