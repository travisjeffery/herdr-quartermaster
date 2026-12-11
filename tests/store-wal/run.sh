#!/usr/bin/env bash
# Run the physical recovery fixtures without exposing the host home, database
# sockets, network, PID namespace, configuration, or a writable source tree.
set -euo pipefail
cd "$(dirname "$0")/../.."
scratch=$(mktemp -d)
trap 'unlink "$scratch/store.test" 2>/dev/null || :; rmdir "$scratch" 2>/dev/null || :' EXIT
go test -race -c -o "$scratch/store.test" .

bwrap --unshare-all --die-with-parent --new-session \
  --ro-bind /usr /usr --symlink usr/bin /bin --symlink usr/bin /sbin \
  --symlink usr/lib /lib --symlink usr/lib /lib64 \
  --ro-bind /etc/passwd /etc/passwd --ro-bind /etc/group /etc/group \
  --ro-bind-try /etc/nsswitch.conf /etc/nsswitch.conf \
  --ro-bind-try /etc/ld.so.cache /etc/ld.so.cache \
  --proc /proc --dev /dev --tmpfs /dev/shm --tmpfs /tmp --tmpfs /run --tmpfs /replacement \
  --dir /home/fixture --ro-bind "$scratch/store.test" /store.test \
  --clearenv --setenv PATH /usr/bin --setenv HOME /home/fixture \
  --setenv USER "$(id -un)" --setenv TMPDIR /tmp --setenv TZ UTC \
  --setenv GORACE atexit_sleep_ms=0 \
  --setenv QM_TEST_WAL_SAME_DEVICE "${QM_TEST_WAL_SAME_DEVICE:-0}" \
  --setenv SOURCE_PID_NS "$(readlink /proc/self/ns/pid)" \
  --setenv SOURCE_MNT_NS "$(readlink /proc/self/ns/mnt)" \
  --setenv SOURCE_NET_NS "$(readlink /proc/self/ns/net)" \
  --chdir /tmp /bin/sh -ec '
    test "$(readlink /proc/self/ns/pid)" != "$SOURCE_PID_NS"
    test "$(readlink /proc/self/ns/mnt)" != "$SOURCE_MNT_NS"
    test "$(readlink /proc/self/ns/net)" != "$SOURCE_NET_NS"
    command -v postgres >/dev/null || test -d /usr/lib/postgresql
    export QM_TEST_WAL_ISOLATED=1
    exec /store.test -test.run "^TestStoreWAL" -test.count=1 -test.v -test.timeout=5m
  '
