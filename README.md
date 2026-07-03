# StrataKV

A persistent, transactional database engine built from scratch in Go — from raw
bytes on disk all the way up to a SQL interface. No ORM, no embedded storage
library, no external database. Every layer is implemented by hand: a
copy-on-write B+tree, memory-mapped page storage, MVCC transactions, secondary
indexes, and a SQL lexer/parser/executor.

It follows the structure of *Build Your Own Database From Scratch in Go*, built
chapter by chapter.

## What it does

```
$ ./stratakv mydata.db
stratakv — type help for available commands
stratakv> CREATE TABLE users (id INT64 PRIMARY KEY, name BYTES, age INT64)
OK
stratakv> INSERT INTO users VALUES (1, 'alice', 30)
OK, 1 row affected
stratakv> INSERT INTO users VALUES (2, 'bob', 25)
OK, 1 row affected
stratakv> SELECT * FROM users WHERE age >= 18 ORDER BY age DESC
+----+-------+-----+
| id | name  | age |
+----+-------+-----+
|  1 | alice |  30 |
|  2 | bob   |  25 |
+----+-------+-----+
(2 rows)
```

The entire database — every table, row, index, and the schema catalog — lives in
a single file on disk, organized as 4 KB pages forming a B+tree.

## Architecture

StrataKV is built in layers, each depending only on the one below it:

```
  SQL layer        lexer → parser → executor        (sql/)
      │
  Table layer      typed rows, encoding, indexes    (table/)
      │
  KV layer         persistence, free list, txns     (kv/)
      │
  B+tree           ordered keys, copy-on-write       (btree/)
```

The connecting idea through every layer is **ordered keys plus copy-on-write**.
Ordered byte-string keys make tables, range scans, and indexes possible.
Copy-on-write — never modifying a page in place, always writing new pages and
flipping a single root pointer — makes persistence, atomicity, and snapshot
isolation fall out almost for free.

### B+tree (`btree/`)

An ordered map of byte-string keys to byte-string values. Internal nodes route,
leaf nodes hold data, and the tree grows and shrinks as needed. Every mutation
is copy-on-write: modified nodes are rewritten to new pages rather than edited in
place, so old versions of the tree remain intact and readable.

### KV / persistence (`kv/`)

Stores the B+tree in a single memory-mapped file of 4 KB pages. A meta page holds
the root pointer; committing a change is a single atomic root-pointer flip
followed by an fsync, so a crash at any point leaves either the old state or the
new state, never a partial one. A free list reclaims pages from deleted data for
reuse.

This layer also implements transactions and **MVCC snapshot isolation**: each
transaction reads from a frozen snapshot of the database and stages its own
writes in an in-memory tree, so it sees its own changes without affecting anyone
else. A version-gated free list prevents pages still visible to an in-flight
reader from being recycled. Writers use optimistic concurrency control —
transactions run without locking and are checked for conflicts at commit time,
with the loser rejected via a serialization failure.

### Table layer (`table/`)

Turns typed rows into sortable keys. Each row is encoded into an order-preserving
byte key (big-endian integers with a flipped sign bit, escaped strings) prefixed
by a 4-byte table/index identifier, so many tables and indexes coexist in one
shared B+tree. Supports composite primary keys and any number of secondary
indexes, with a self-describing schema catalog that lets the database remember
its own structure across restarts. Multi-key operations (a row plus its index
entries) commit atomically.

### SQL layer (`sql/`)

A three-stage pipeline turning SQL text into engine calls:

- **Lexer** (`token.go`) - tokenizes SQL into keywords, identifiers, literals,
  and operators.
- **Parser** (`parser.go`) - a recursive-descent parser building an AST, with
  proper operator precedence for `WHERE` expressions.
- **Executor** (`exec.go`) - walks the AST and calls the engine, choosing a point
  lookup, range scan, or secondary-index scan based on the query.

## Supported SQL

```sql
CREATE TABLE users (id INT64 PRIMARY KEY, name BYTES, age INT64)
CREATE TABLE events (a INT64, b INT64, note BYTES, PRIMARY KEY (a, b))
CREATE TABLE items (id INT64, sku BYTES INDEXED, qty INT64)

INSERT INTO users VALUES (1, 'alice', 30)
INSERT INTO users (id, name, age) VALUES (2, 'bob', 25)

SELECT * FROM users WHERE id = 1                     -- point lookup by primary key
SELECT * FROM users WHERE age >= 18 AND age <= 65    -- range scan
SELECT name FROM users WHERE id = 1                  -- column projection
SELECT * FROM users ORDER BY age DESC                -- ordering
SELECT * FROM items WHERE sku = 'ABC'                -- secondary-index lookup
SELECT * FROM users                                  -- full scan

UPDATE users SET name = 'robert' WHERE id = 2        -- partial update (read-modify-write)
DELETE FROM users WHERE id = 3
```

Types are `INT64` and `BYTES`. Primary keys can be single-column (inline
`PRIMARY KEY`) or composite (table-level `PRIMARY KEY (a, b)`). Columns marked
`INDEXED` get a secondary index.

## Getting started

Requires Go 1.22+.

### Quick start (build and run locally)

```sh
go build -o stratakv ./cmd/stratakv
./stratakv mydata.db
```

This builds the `stratakv` binary in the current directory, so it's run as
`./stratakv`. The database file is created if it doesn't exist.

### Install as a command

```sh
go install ./cmd/stratakv
stratakv mydata.db
```

`go install` places the binary in your Go bin directory (usually `~/go/bin`). If
that directory is on your `PATH`, you can then run `stratakv` from anywhere
without the `./` prefix.

### REPL commands

```
help           show available commands
tables         list all tables
schema <name>  show a table's structure
clear          clear the screen
exit / quit    exit
```

Anything else you type is run as SQL. The REPL also reads from stdin, so you can
pipe a script:

```sh
echo "SELECT * FROM users;" | ./stratakv mydata.db
```

## Running the tests

```sh
go test ./...
```

The suite covers the B+tree, persistence and crash-recovery, the free list
(including a randomized fuzz test against a reference map), transactions and
abort semantics, snapshot isolation and read-your-own-writes, conflict
detection, and the full SQL pipeline end to end.

## Project layout

```
btree/   B+tree core and iterators
kv/      persistence, free list, transactions, MVCC
table/   relational layer: rows, encoding, indexes, schema catalog
sql/     lexer, parser, executor
cmd/     the interactive REPL
```

## Status and limitations

The storage engine and a single-table SQL layer are complete and tested. Known
limitations, all bounded:

- Queries are single-table — no `JOIN`.
- No aggregates (`COUNT`, `SUM`, `GROUP BY`) yet.
- `WHERE` supports `AND` and comparisons, not `OR`.
- MVCC concurrency control is implemented but the transaction lifecycle is
  serialized by a single mutex; it has not yet been stress-tested under many
  concurrent goroutines.
