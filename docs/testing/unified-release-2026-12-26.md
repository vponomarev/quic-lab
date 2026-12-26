# QUIC Lab 0.9.5-pre.18 verification

Runtime source `ad717d9`. Android code 83, signed debug APK for arm64-v8a
and x86_64. The preview certificate matches pre.17. Native bytes match the
fresh AAR, 16 KiB ELF and APK alignment and MDM assets passed. All 19 JVM
tests passed. Lint reported 0 errors and 108 warnings. No instrumentation run.

On Android 12, an in-place update retained VPN and MDM state. Background health
changed to 25 seconds, foreground RTT to 1 second. A batch cleared the queue
301 seconds after the previous upload. After a controlled server restart the
phone reconnected over LTE in about eight seconds without user intervention.
Traffic flowed in both directions and a fresh QUIC response measured 30 ms.
An automatic HTTPS exit-IP request through the restored tunnel succeeded.
Existing TCP flows can fail during the restart. No overnight power measurement.

On Debian 13, Go 1.26.8, the first CI run failed in
`TestRealAllowedDeniedAndNonRootServerCredentials` with service_unavailable.
Three isolated runs passed. The full uncached `go test -tags ci ./...` rerun
passed, as did `go vet -tags ci ./...`, 60 server installer tests and 34 VPN
control, network, lifecycle and systemd guard tests. The native Windows Go
suite still has the same platform failures as pre.17. No privileged namespace
or container tests were run on the shared build host.

Each Linux server archive has six executable binaries with the expected ELF
architecture. The four existing amd64 processes were updated and checked by
executable hash, service state, applied VLESS revision and public capabilities.
No new services or interface migrations. ARM64 was cross-compiled only.
Linux GUI help and dynamic dependencies passed, 54 runtime module licenses.
Windows payload hashes (466), driver signature, offline contracts, application
selection, WPF UI and installer checks passed. The installer is unsigned.
Neither desktop client was installed on a live system during this release.
