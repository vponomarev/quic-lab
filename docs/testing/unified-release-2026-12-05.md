# Release verification: 0.9.5-pre.17

Runtime build input: `ee253ee`; later changes update the archive regression test
and this record only. All five binary assets were rebuilt. Source archive for
Linux contained tracked files only, excluding local artifacts and credentials.

## Android

Code 82 / 0.9.5-pre.17; fresh Go 1.26.8 native AAR, arm64-v8a and x86_64.
Gradle build, lint (0 errors, 111 warnings, 1 information item), 15 JVM tests,
and instrumentation APK compilation pass. Instrumentation tests were not run.
APK v2 signature matches the existing preview certificate; APK/native 16KB
alignment, AAR/APK native byte equality and embedded MDM assets pass.
QUIC, AWG, HTTPS and VLESS status/RTT were verified on Redmi Note 9 Pro using
the same application logic before the version bump; final release APK was not
installed on the phone. QUIC was restored after the checks.

## Linux

Fresh `go test -tags ci ./...` and `go vet -tags ci ./...` pass on Debian 13.
60 installer tests and 34 VPN network/lifecycle/control/harness guard unit tests
pass. The archive test fixture was extended for the new WG/AWG files and binary
content preservation after exposing its outdated file list.
Both server archives contain six executable ELF binaries of the correct
architecture. amd64 server example `-check-config` passes with a synthetic
CREDENTIALS_DIRECTORY path; ARM64 execution is not tested.
Linux GUI `--help` and dynamic library resolution pass. No fresh desktop install
or live desktop VPN test was performed. Historical namespace/systemd acceptance
and its limits are in ../vpn-interfaces-verification.md; privileged tests were
not repeated on the shared build host.

## Windows

Go 1.26.8 and .NET 10.0.13; all 466 payload manifest hashes match.
Contract, application selection, WPF fake-service UI and installer integrity/
ownership tests pass. Wintun signature is valid; application and installer are
unsigned. No fresh Windows install or live VPN test was performed.

## Publication scope

Five binary artifacts, release-manifest.json and SHA256SUMS.txt on GitHub.
The site update changes only the APK and its version/hash metadata, with backup
and rollback; runtime server deployment and client migration are separate tasks.

## Publication results

GitHub prerelease v0.9.5-pre.17 is public with all seven assets; GitHub SHA256
and byte counts match the local files. Immutable tag: 2dca32232953e5d72e5e366e368f3879dc2a1c0e.
Both main and codex/server-exits were advanced without force.

The site now reports Android code 82 / 0.9.5-pre.17. Independent public download
verified 60,819,385 bytes with SHA256
1701e510cacc4ce8dfaa3cc31062c414bf48733879d25208896a890c7c858f15,
matching the GitHub release asset and public metadata.
All four services are active/running with NRestarts=0; AWG, transit and VLESS
PIDs did not change. The main service restarted to load metadata.
Rollback copies are retained at /opt/quic-lab/rollback/apk-pre17-20261205.
No runtime server binary, routing setting or client profile was changed.
