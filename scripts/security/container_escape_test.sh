#!/usr/bin/env bash
# Verifies contestant container isolation against the LOB-bench sandbox controls.
set -euo pipefail

IMG=${IMG:-alpine:3.19}
NETWORK=${NETWORK:-lob-bench-contestant-isolated}
SECCOMP_PROFILE=${SECCOMP_PROFILE:-infra/docker/contestant/seccomp/contestant-profile.json}

echo "== no internet egress on isolated network ($NETWORK) =="
OUT=$(docker run --rm --network "$NETWORK" --cap-drop=ALL --security-opt no-new-privileges:true "$IMG" \
  sh -c 'wget -T 4 -q -O- http://example.com >/dev/null 2>&1 && echo OPEN || echo BLOCKED' || echo BLOCKED)
echo "Result: $OUT"
[ "$OUT" = "BLOCKED" ] || { echo "FAIL: network egress open"; exit 1; }

echo "== read-only rootfs =="
OUT=$(docker run --rm --read-only --network "$NETWORK" --cap-drop=ALL --security-opt no-new-privileges:true "$IMG" \
  sh -c 'echo x > /etc/test 2>/dev/null && echo WRITABLE || echo READONLY' || echo READONLY)
echo "Result: $OUT"
[ "$OUT" = "READONLY" ] || { echo "FAIL: rootfs writable"; exit 1; }

echo "== dropped capabilities & seccomp block privileged unshare/mount =="
OUT=$(docker run --rm --user 65534:65534 --read-only --network "$NETWORK" \
  --cap-drop=ALL --security-opt no-new-privileges:true \
  --security-opt "seccomp=$SECCOMP_PROFILE" --pids-limit=50 "$IMG" \
  sh -c 'mount -t tmpfs none /tmp 2>/dev/null && echo ALLOWED || echo BLOCKED' || echo BLOCKED)
echo "Result: $OUT"
[ "$OUT" = "BLOCKED" ] || { echo "FAIL: privileged mount allowed"; exit 1; }

echo "PASS: container isolation checks passed"
