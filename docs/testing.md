# Running the tests

The Postgres-backed tests need the PostgreSQL server binaries (`initdb`,
`postgres`, `pg_ctl`, `psql`) on `PATH` or under `/usr/lib/postgresql/*/bin`.
They skip when the binaries are missing.

```sh
go test -buildvcs=false -count=1 ./internal/store/postgres/
go test -buildvcs=false -count=1 -run '<filter>' .
```

The root package has more than 2,000 tests. Run it with a `-run` filter while
you work.

Every pull request and every push to main runs `go vet ./...` and
`go test ./...` on `ubuntu-latest` (`.github/workflows/test.yml`), as the
check named "go vet + go test".

## Where test clusters live

The store requires `fsync=on`, so on a disk-backed filesystem every commit in a
test cluster waits on the disk. Test clusters therefore live on tmpfs:

- `QM_PG_TEST_DIR` sets the directory for test clusters.
- Without it, clusters go to `/dev/shm`, then `/tmp`, when either is a writable
  tmpfs with room. Otherwise they go to `os.TempDir()`.
- This holds even with `QM_TEST_KEEP_TMPDIR=1`. That variable keeps other test
  scratch on the inherited `TMPDIR`, which also slows the root package's
  file-heavy tests when that directory is on disk.

`internal/store/postgres` runs `initdb` once per checksum setting for each test
run, and copies that data directory for each cluster. A copied cluster is
independent but shares its system identifier with the template. A test that
needs its own system identifier sets `pgClusterOpts.FreshInitDB`.
`QM_PG_TEST_FRESH_INITDB=1` runs `initdb` for every cluster.

A killed run's clusters and directories are cleaned up by `internal/testleak`.
