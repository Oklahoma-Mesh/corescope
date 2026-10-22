# Frontend tests

`test-all.sh` is the authoritative list of standalone frontend suites.
`npm run test:unit` invokes it. `npm test` and `npm run test:coverage` wrap
the same runner with coverage reporting.

The inventory currently covers 347 suites: 216 standalone suites in the
runner and 131 suites classified separately by their prerequisites.

Run `npm run test:unit` from a checkout with Node.js, a POSIX shell, Bash, and
Python 3 available. The XSS gate's fixture test uses Bash and Python. On
Windows, use Git Bash and ensure `python3` resolves to Python 3 rather than a
Microsoft Store alias; set `PYTHONUTF8=1` for the gate's Unicode output.
No server or browser is started by this runner.

Tests live in `tests/unit/` (standalone Node, run by `test-all.sh`) and
`tests/e2e/` (needs a browser, a server or extra tooling). They run from the
repo root, and refer to it as `REPO_ROOT`. When adding a `test-*.js` file:

1. If it runs standalone, put it in `tests/unit/` and add its
   `node tests/unit/test-name.js` command to `test-all.sh`.
2. Otherwise put it in `tests/e2e/` and add it to `scripts/non-unit-tests.json`, with a prerequisite or
   reason explaining why it belongs outside the unit runner.
3. Run `node tests/unit/test-test-inventory.js`. The guard rejects `test-*.js`
   files in the repo root, unclassified files,
   duplicate assignments, removed files left in a list, undocumented groups,
   and local/CI entry points that bypass the unit runner.

The separate inventory distinguishes plain Node Playwright scripts, suites
requiring the `@playwright/test` runner, and the `jsdom` integration suite.
Those last two dependencies are not currently declared in `package.json`;
classification records that limitation rather than installing them implicitly.
Only use local servers for browser tests, never production.

## E2E database

The E2E suites run against a server on a Postgres database built from the
captured fixture. `scripts/e2e-db.sh` builds it in a schema of its own (the
schema is dropped and rebuilt on every run): it creates the tables with
`corescope-ingestor -init-db`, loads `test-fixtures/e2e-fixture.sql`, moves the
timestamps to now (`e2e-freshen.sql`) and adds the rows the suites seed
(`e2e-seed.sql`). It needs `psql` and a built ingestor (`INGESTOR`, default
`./corescope-ingestor`), and prints the connection string to start the server
with:

```sh
make build
DSN=$(INGESTOR=dist/corescope-ingestor scripts/e2e-db.sh "postgres://user:pass@localhost/corescope_test?sslmode=disable" e2e)
CORESCOPE_POSTGRES_DSN="$DSN" dist/corescope-server -port 13581 -public public &
BASE_URL=http://localhost:13581 node tests/e2e/test-e2e-playwright.js
```

`CHROMIUM_PATH` points the suites at a system Chromium.

## Path Inspector route fixture

`tests/e2e/test-path-inspector-e2e.js` requires the real fixture API. Its rows
are part of `test-fixtures/e2e-seed.sql`, so a database built by
`scripts/e2e-db.sh` has them:

```sh
CHROMIUM_REQUIRE=1 BASE_URL=http://localhost:13581 node tests/e2e/test-path-inspector-e2e.js
```

The seed adds four synthetic GPS repeaters and four persisted neighbor edges.
Prefixes `f20601,f20602,f20603` produce two paths through different middle
repeaters. The suite requires trusted hop evidence, clicks both Show on Map
buttons, checks the real Leaflet segment coordinates, and verifies all previous
route objects leave the map when the candidate changes. Missing seeds fail;
there is no candidate-dependent skip. The seed does not add packets or alter
their ordering.

The historical claim that low scores remove all candidates is not how the
current inspector works: scores are floored, and path trust marks evidence.
An empty candidate list means at least one prefix has no relay candidate.
Deterministic prefixes avoid relying on whichever graph neighbors sort first.
