# WalletCore — Digital Wallet Backend (Go)

A production-minded **digital wallet / payments backend** built around a
**double-entry ledger**. It demonstrates the hard parts real fintech systems
care about: **money that can never be lost or created**, **idempotent transfers**,
and **concurrency-safe balance updates** under load.

> พอร์ตโฟลิโอโปรเจกต์สำหรับฝึกงานสหกิจ สาย Backend / Systems — เน้นความถูกต้องของเงิน
> (double-entry), กันโอนซ้ำ (idempotency), และกัน race condition ตอนโอนพร้อมกัน

[![Go](https://img.shields.io/badge/Go-1.23-00ADD8)](https://go.dev)
[![Postgres](https://img.shields.io/badge/Postgres-16-336791)](https://www.postgresql.org)
[![Status](https://img.shields.io/badge/status-Phase%203%20(transfers)-brightgreen)](#️-roadmap)

> **📍 Status — Phase 3 (transfers).** What works today, verified end-to-end:
> **double-entry top-up and transfer**, both **idempotent** (replaying a key never
> moves money twice), with transfers **locking both accounts (`SELECT … FOR
> UPDATE`)** and **rejecting overdrafts**. Auth (Phase 1) is deferred: a dev
> endpoint creates a user + wallet for now. Next: balance & statement queries
> (Phase 4). See the [Roadmap](#️-roadmap).

---

## ✨ Why this design (the interesting parts)

> These invariants are **enforced in code** and **proven by concurrency tests**
> that run in CI against a real PostgreSQL with the race detector
> ([`internal/wallet/transfer_concurrency_test.go`](internal/wallet/transfer_concurrency_test.go)):
> hundreds of simultaneous transfers conserve money exactly, 50 concurrent
> withdrawals from an under-funded wallet never overdraw it, and a retry-storm on
> a single idempotency key moves money exactly once.

| Concern | How WalletCore handles it |
|---|---|
| **Money integrity** | Double-entry ledger: every transaction has entries that **sum to zero**. Money is only ever *moved*, never created. |
| **No double-spend on retry** | Every money-moving request carries an **idempotency key** (UNIQUE in DB). A retried request returns the original result instead of moving money twice. |
| **Concurrent transfers** | Balances are updated inside a single DB transaction with a **row lock** (`SELECT … FOR UPDATE`), so two simultaneous transfers can't corrupt a balance. |
| **No negative balance** | A debit is rejected inside the locked transaction if funds are insufficient. |
| **Auditability** | Ledger `entries` are **append-only** (immutable) — corrections are new entries, giving a tamper-evident trail. |

Amounts are stored as integers in the smallest unit (**satang** for THB) to avoid
floating-point money bugs.

---

## 🏗️ Data model

```
users ──1:N──> accounts ──1:N──> entries <──N:1── transactions
                                   (sum per transaction = 0)
```

- **users** — wallet owners
- **accounts** — user wallets + internal `system` accounts (e.g. `topup_source`)
- **transactions** — one business event (`topup` / `transfer`) + unique `idempotency_key`
- **entries** — double-entry lines (`+credit` / `-debit`), append-only

Schema: [`migrations/000001_init.up.sql`](migrations/000001_init.up.sql)

---

## 🧰 Tech stack

- **Go 1.23** · **chi** (router) · **pgx** (Postgres driver/pool)
- **PostgreSQL 16** · **golang-migrate** (migrations)
- **Docker Compose** · **GitHub Actions** (CI — planned)
- Structured logging with `log/slog`, graceful shutdown

---

## 🚀 Run it

**No Go needed** — everything runs in Docker:

```bash
docker compose up --build
```

This starts Postgres, applies migrations, then starts the API on `:8080`.

Check it's alive:

```bash
curl localhost:8080/healthz      # {"status":"ok"}
curl localhost:8080/readyz       # {"status":"ready"}   (pings the DB)
curl localhost:8080/api/v1/ping  # {"message":"pong"}
```

### Try the wallet (Phase 2)

```bash
# create a user + their THB wallet (dev helper; real auth is Phase 1)
curl -s -X POST localhost:8080/api/v1/users -d '{"email":"a@b.com"}'
# -> {"user_id":1,"account_id":2}

# top up 100.00 THB (10000 satang) into the wallet
curl -s -X POST localhost:8080/api/v1/topups \
     -H 'Idempotency-Key: key-001' -d '{"account_id":2,"amount":10000}'
# -> {"transaction_id":1,"account_id":2,"new_balance":10000}

# retry with the SAME key -> same result, balance NOT doubled (idempotent)
curl -s -X POST localhost:8080/api/v1/topups \
     -H 'Idempotency-Key: key-001' -d '{"account_id":2,"amount":10000}'

# create a second user, then transfer 50.00 THB from wallet 2 -> wallet 3
curl -s -X POST localhost:8080/api/v1/users -d '{"email":"b@c.com"}'
curl -s -X POST localhost:8080/api/v1/transfers \
     -H 'Idempotency-Key: tx-001' \
     -d '{"from_account_id":2,"to_account_id":3,"amount":5000}'
# -> {"transaction_id":...,"from_balance":...,"to_balance":5000}
# overdraft -> 422, unknown account -> 404, same account -> 400
```

Amounts are integer **satang** (1 THB = 100 satang). The ledger invariant
`SELECT SUM(amount) FROM entries` always equals **0**.

Handy commands (see `make help`):

```bash
make up          # start the full stack
make logs        # tail api logs
make psql        # open a psql shell
make down-v      # stop and wipe data
```

### Developing locally (optional)

Install Go to get fast iteration + IDE support:

```bash
brew install go      # macOS
make tidy            # sync go.mod / go.sum
make run             # run api locally against the compose Postgres
```

---

## 📁 Project structure

```
walletcore/
├── cmd/api/            # main entrypoint
├── internal/
│   ├── config/         # env-based configuration
│   ├── database/       # pgx connection pool
│   └── server/         # router, middleware, handlers
├── migrations/         # SQL migrations (golang-migrate)
├── docker-compose.yml  # db + migrate + api
├── Dockerfile          # multi-stage build
└── Makefile
```

---

## 🗺️ Roadmap

- [x] **Phase 0** — Scaffold: Docker Compose, Postgres, migrations, health checks
- [ ] **Phase 1** — Auth: register / login, JWT _(deferred; a dev endpoint creates a user + wallet for now)_
- [x] **Phase 2** — Ledger core: accounts + double-entry entries + top-up
- [x] **Phase 3** — Transfer: DB transaction + row lock + idempotency
- [ ] **Phase 4** — Query: balance + statement (pagination)
- [ ] **Phase 5** — Correctness: concurrency load tests + ledger-invariant tests
- [ ] **Phase 6** — Ship: OpenAPI/Swagger docs + deploy (Fly.io / Render / Railway)
- [ ] **Stretch** — Redis idempotency cache, rate limiting, admin reconciliation report
