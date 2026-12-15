# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

#### Several Mining Ports in One Process - December 9, 2026

- **One process can serve several mining ports, each with its own share difficulty.** A `ports` list in the `proxy` section (`difficulty`, and a `stratum` and/or `http` address for each) replaces one process and one config file per port. See [Several ports in one process](README.md#several-ports-in-one-process)
  - The ports share one connection to the node (one `eth_getWork` poll instead of one per port), one Redis connection pool and one policy. New work goes to every port at the same moment, each with its own share target
  - A share is checked against, and credited with, the difficulty of the port the miner came in on; `eth_getBlockByNumber` on an HTTP port gives that port's difficulty, as it gave the single port's before
  - A config without `ports` works as before. One that has `ports` and also `listen`, `difficulty` or `stratum.listen` is refused at start, as is a port with no difficulty or no address, or a stratum address while `stratum.enabled` is false
  - The stratum accept loop ends when its listener is closed (it looped on the error before)

#### Redis Sentinel - December 8, 2026

- **The pool can follow a Redis master that Sentinel moves.** With a `sentinel` object in the `redis` section (`name`, `nodes`, and optionally `password` and `addressMap`) the pool asks the Sentinels where the master is instead of using `endpoint`. When Sentinel promotes a replica, the pool drops its connections to the old master and opens new ones to the new master. Without `sentinel` nothing changes. See [Redis with a standby (Sentinel)](README.md#redis-with-a-standby-sentinel)
  - `addressMap` maps the private addresses Sentinel reports to addresses a pool host can reach
  - The flat `sentinelAddrs`, `masterName` and `sentinelPassword` keys removed below stay ignored, so an old config file that still carries them does not switch to Sentinel
  - A command is still sent once and still waits for its reply however long it takes. So that a host that went down without closing its connections does not hold them, the connections of the Sentinel mode give up on a peer whose kernel stops answering: TCP keep-alive as go-redis's own dialer sets it, and on Linux a 45-second `TCP_USER_TIMEOUT` for data that is never acknowledged
  - Tests start their own `redis-server` and Sentinels, with passwords on both, and force a failover. CI installs `redis-server` for them

#### Live Price Feed & Faucet Fix - June 12, 2026

- **VBC Price Auto-Fetch**: Mining calculator now automatically fetches live VBC price
  - New `/api/price` endpoint fetches the price from an exchange ticker API (since removed)
  - Falls back to the explorer.virbicoin.com price API
  - 60-second cache with automatic refresh
  - Shows "🟢 Live" indicator and price source in the calculator UI
  - Users can still manually override the price
- **Faucet Total Sent Overflow Fix**: Fixed negative Total Sent display
  - Root cause: `totalSent` (int64) overflowed when accumulated wei exceeded 9.22×10^18
  - Changed `totalSent` from `int64` to `*big.Int` for unlimited precision
  - Redis storage changed from `INCRBY` (int64 limited) to `SET` (string-based)
  - Auto-corrects already-overflowed values on startup by recalculating from `totalRequests × amount`
  - Frontend API now properly passes `totalSentFormatted` from backend

### Removed

#### New Relic Agent (gorelic) - December 8, 2026

- Removed the `gorelic` agent and the `newrelicEnabled` / `newrelicName` / `newrelicKey` / `newrelicVerbose` settings
  - It reported through New Relic's Plugins platform, which New Relic shut down in 2021, so it could no longer send anything
  - It was off unless `newrelicEnabled` was true. Old config files that still carry the four keys load as before (unknown keys are ignored)

#### Unused Redis Settings - December 8, 2026

- Removed the `sentinelAddrs`, `masterName`, `sentinelPassword` and `username` keys of the `redis` section
  - Nothing read them: the pool has always connected to `endpoint` alone, and a Sentinel setup or an ACL user set there was silently ignored. The comment that promised a Sentinel failover client was wrong
  - Old config files that still carry them load as before (unknown keys are ignored)

### Changed

#### Release Workflow and CI Permissions - December 13, 2026

- **A release is built only from a signed, annotated tag (`git tag -s`) whose commit is on `main`.** The release workflow checks this first and stops before the build for any other tag. A manual run is a test build and publishes nothing: it no longer takes a free-text tag name, which could publish any branch under any version
  - The release is created as a draft with the binaries and their SHA-256 files attached (the repository uses immutable releases, which accept no files after publishing); publish it by hand
  - Only the job that creates the draft release has write access to the repository. Lint, test and build are read-only
  - The Docker job, which had never been enabled, is gone
- Both workflows pin the actions they use to a commit instead of a movable tag, and start from a read-only token

#### Redis Client: go-redis v9 - December 8, 2026

- **The pool talks to Redis through `github.com/redis/go-redis/v9` (v9.24.1)** instead of `gopkg.in/redis.v3` 3.6.4, last released in 2016
  - Tests against a real Redis now cover the storage code (93 % of it: shares, found blocks, credits, payouts, statistics) and the faucet's counters. They were written and passed against redis.v3 first; their checks are unchanged
  - Three settings keep how redis.v3 talked to Redis. A command is sent once: go-redis would send it again after a lost reply, and a transaction that had already run would count a share, a credit or a payment twice. A command waits for its reply however long it takes: go-redis would give up after 5 seconds, and a block write that gave up after its transaction ran would leave the found block credited to nobody. The protocol stays RESP2
  - When every connection is busy, a command now waits up to 30 seconds for one, where redis.v3 gave up after 1 second. `poolSize` 0 now means 10 connections per CPU (it was 10)
  - A new connection is dialed once, as redis.v3 did (December 9). go-redis tries five times by default, each attempt up to the 5-second dial timeout, so with a Redis host that does not answer at all every command waited 25 seconds instead of 5 before it failed (measured; a refused connection fails at once either way)
  - The keys and values in Redis are unchanged, so a running Redis needs nothing done
- Building needs Go 1.26 (`go.mod` now says `go 1.26.0`; CI and the Dockerfile already used 1.26)
- redis.v3's own dependencies are gone from `go.mod`: `garyburd/redigo`, `onsi/ginkgo`, `onsi/gomega` and `bsm/ratelimit`

### Fixed

#### Payouts, Credits and Found Blocks: Nothing Is Paid or Credited Twice, or Lost, When a Process Stops - December 15, 2026

- **A payout is one signed transaction, kept in Redis before it is sent.** The node signs the transfer (`eth_signTransaction`) and the module checks what was signed: sender, receiver, amount, nonce, no data. The payout lock, the debit, the pending payment and the signed transaction (a new key, `payments:sending`) are then written in one step. The module hands that transaction to the node (`eth_sendRawTransaction`), waits for it to be mined and writes the payment in one step
  - Before, the debit, `eth_sendTransaction` and the payment record were separate steps, and what had been sent was kept in memory only. A module that stopped between two of them left a debit that could not be told from a payment
  - Every round, and so every start, first goes on with the payout under way: it looks the transaction up, hands it to the node again when the node does not have it, and writes the payment once it is mined. It never signs a second transaction for the same debit, and credits nothing back by itself
  - A payment is written as paid when its transaction is mined; it was written when the transaction was sent. The account page shows the amount as "Payout in progress" until then
  - An error of Redis or of the node during a payment ends the round, and the next round goes on from Redis. Payouts halt only when the pool account holds too little for a payment. This replaces what the December 10 entry below says about a dropped transaction (it is sent again, payouts do not halt) and about the transaction kept in memory
  - Two payouts processes at once pay every account once
  - Checked against Gvbc 1.10, Gvbc 1.9 and Ovbc on closed chains: both know the same transaction when it is handed to them again (`already known`, `Transaction with the same hash was already imported.`)
- **`RESOLVE_PAYOUT=1` looks at the chain.** It writes a payout whose transaction is mined as paid, leaves one that can still be mined, and credits back only one whose nonce another transaction of the pool account has taken, 30 blocks deep. It used to credit back whatever was pending, also a payment that had been made, which was then paid a second time. A lock with nothing pending is removed now (it stayed, under the message `Payouts unlocked`). Pending payments that an older version left are credited back as before
- **The unlocker writes each block once.** Each of its writes (immature, matured, orphan) runs only while the block is still in the list it is taken from, checked in the same transaction. A second unlocker, or one started again after a write whose answer was lost, credits no round twice
- **A found block is recorded in one step, before the next work is read.** The round's shares, the candidate and the statistics are written by one script, together or not at all; the candidate used to be written after the transaction, and a stop in between left a round that no block was credited for. While Redis gives errors the proxy writes the record again, for up to 30 seconds, and the script does not record a block twice. A record that Redis takes late, after another block's, has only the finder's last share in its round
- **One refresh of the block template runs at a time.** Two at once could put an older template over a newer one
- `docs/PAYOUTS.md` is rewritten for this: the payout under way and its three states, "Transaction Cannot Be Sent", the upgrade and the way back to an older version
- Tests: a fake node that signs real transactions, a payer stopped at seven points and followed by a new one, two payers and two unlockers at once, the reward vectors through both stages of the unlocker, and `storage/redistest`, a go-redis hook that makes a request fail before or after Redis ran it

#### Website: The Block Reward Follows the Reduction Schedule - December 15, 2026

- **The home page, the calculator and the account page's round estimate read the reward at the height of the block being mined** from `block.reduction.schedule` in `www/config.json` (`getCurrentReward()` in `src/lib/poolConfig.ts`). They used the fixed `block.reward`, so from block 4,200,000 they would have gone on showing 8 VBC instead of 7, and the calculator would have promised 14 % too much. The blocks pages already read the schedule
  - While `/api/stats` gives no height (not loaded yet, no node reporting), and in a config without a schedule, the value is `block.reward` as before
  - Display only: what the pool credits and pays does not depend on it

#### Block Solutions: A Block Whose Answer Was Lost Is Recorded From the Node's Chain - December 10, 2026

- **When a block's solution is sent again and the node then answers false, or never answers, the proxy looks up the block at the work's height in that node's chain** (`eth_getBlockByNumber`). When that block's nonce and mix digest are the solution's, an attempt whose answer was lost made the block, and it is recorded as a block candidate, as one the node took. Before, it was credited as a share: Ovbc answers false to a solution whose block is already in its chain, so the block was mined, and its reward went to the pool's account, but with no candidate the unlocker never shared it out to the miners
  - Only a match is recorded (a candidate starts a new round). When the block at that height is another one (the solution lost the race), or the node has none there within the same three attempts and 15 seconds, the solution is credited as a share, as before
  - A first attempt answered false (the node turns the block down) is not looked up, and Gvbc, which takes the same solution again, needs no lookup
  - `rpc.GetBlockReply` reads the block's `mixHash`
- `proxy/submit_test.go`: an answer that was lost, with the block in the node's chain at the first or the second look, is recorded as a block (failed before this fix); a solution beaten by another block at its height is credited as a share

#### Payouts: Nothing Is Sent While a Payout Tx That Timed Out Waits to Be Mined - December 10, 2026

- **After a payout tx is not mined within `receiptTimeout`, the next rounds ask the node about it before they send anything** (`eth_getTransactionReceipt`, then `eth_getTransactionByHash` through a new `rpc.GetTxByHash`):
  - Mined: the round pays the payees that are left, as before
  - Still in the node's pool, unmined, or the node cannot be asked: the round sends nothing, and payouts go on by themselves once it is mined. Before, the next round sent the next payment, which took the next nonce and waited behind the first; every round debited and wrote one more payment that was not made
  - The node does not know it any more (it was dropped): payouts halt, as its payee was debited but not paid. A new tx would take its nonce. See "Transaction Didn't Confirm" in `docs/PAYOUTS.md`
- The tx is kept in memory: after a restart of the payouts module the next round pays as usual, so the docs say to restart it only once that tx is settled
- `payouts/payer_test.go`: the rounds after an unmined tx send nothing while the node holds it or cannot be asked, and pay once it is mined; a dropped tx halts payouts (both failed before this fix)

#### Block Solutions: Sent to the Node That Gave Out the Work, and Again When It Gives No Answer - December 9, 2026

- **A block's solution goes to the node that gave out its work**, also when the proxy has moved to another upstream since. Another node does not know the work and turns the block down; before, the solution went to whichever upstream was current
- **When that node gives no answer or an error, the solution is sent to it again**: up to three attempts, and none after 15 seconds, as the miner waits for the answer. The node keeps its work for several blocks, so a solution whose first attempt never reached it still makes the block. When only the answer was lost, Gvbc takes the same solution again; Ovbc answers false, the block being already in its chain
- **A block's solution that the node does not take is credited as a share**: it meets the share difficulty. Before, one the node turned down counted as an invalid share, and one it gave no answer for credited nothing
- **A share that comes before any work no longer stops the proxy.** When the node had not answered since the start, the share was checked against a template that did not exist, and a stratum share then stopped the whole process. It is now answered "Work not ready" and not counted against the miner
- An `eth_submitWork` answer without a result is an error instead of a stop
- `proxy/submit_test.go`: a share before any work, over stratum and HTTP; a block after a move to another upstream; a node that answers only the third attempt; a node that turns the block down or never answers (all four failed before this fix)

#### Website: Port Difficulties on the Help Page, and No Sideways Scrolling - December 9, 2026

- The help page's ports section is titled "Difficulty by Port" (it was "Static Difficulty Ports") and says under the list that the pool does not adjust a port's difficulty, and that while the network's difficulty is below a port's, the port counts shares at the network's difficulty, as the proxy does since the fix below. The answer about the ports in the FAQ says the same
- The unused texts `help.difficulty` and `help.difficultyDesc`, which said that the pool adjusts the difficulty and that `address.worker_name+diff` sets it, are removed: vbc-pool does neither
- **No page or table scrolls sideways any more, from a 320-pixel phone up** (checked on every page in the three languages at widths from 320 to 1280 pixels):
  - Help: the miners' command lines and the server's address wrap. They made the page scroll sideways at 390 pixels and below, and the command boxes scrolled sideways up to tablet widths
  - Footer, on every page: a phone shows the pool's address shortened, with the whole address in its tooltip. The whole address made every page scroll sideways at 320 pixels
  - Header, on every page: the menu bar is shown from 1280 pixels, and the menu button below that. At 1024 pixels the menu bar's English labels made every page scroll sideways
  - Blocks: the hash column is shown from 1024 pixels (whole from 1280), and a phone shows a block's time under its height and its effort under its reward (a pending block's network difficulty under its effort); an orphan is marked in the reward's place while the hash column is not shown. The table scrolled sideways at 1024 pixels and below, and the pending blocks' table on a phone. The three tabs above the table fit a phone, without their icons and counts (the cards above show the counts); the last tab was cut off
  - Miners, payments, and an account's workers and payments: a phone leaves out the columns it can do without and shows their values under the others (a miner's status and last share, a payment's time, a worker's last share; an offline worker says so under its hashrate, and a worker's average is left out), and shows addresses, transactions and payment amounts shortened, with the whole value in a tooltip. The miners', payments' and workers' tables scrolled sideways at 390 pixels and below
  - Faucet: the address box no longer pushes the wallet button off a 320-pixel screen
  - Calculator: the live coin price is filled in with six significant digits. Its whole value, such as 0.000806363061706556, was cut off in the box at tablet widths
- An account's payments table had its headings in English in every language; they follow the chosen language now

#### Mining Ports: Blocks Are No Longer Lost on a Port Above the Network's Difficulty - December 9, 2026

- **While the network's difficulty is below a port's, the port gives its miners the block's share target, and checks and credits their shares at the block's difficulty.** Before, it gave the port's own target. A miner sends only the solutions that meet the target it is given, so every block solution between the two difficulties was kept back: at a network difficulty of about 17 billion, a port at 44 billion lost about 6 blocks in 10 and one at 99 billion about 8 in 10
  - The difficulty is set for each piece of work: the port's, or the block's when that is lower (from the target `eth_getWork` gives). A port below the network's difficulty works as before
  - It applies to the work's target over stratum and HTTP, new jobs, the difficulty `eth_getBlockByNumber` gives, the share check, and the difficulty a share or block is credited with
- `proxy/ports_test.go`: on a port above the block's difficulty, the work over stratum and HTTP, a new job and `eth_getBlockByNumber` give the block's target and difficulty, and the block's solution goes to the node and is credited at the block's difficulty (both failed before this fix); a port below keeps its own

#### Stratum: The Connection Is Closed When a Miner Hangs Up or Floods - December 9, 2026

- **The proxy now closes a stratum connection on every way a miner's turn ends**: it hangs up, sends a line longer than 1024 bytes, sends a request that is not JSON, breaks the protocol or times out. Before, it closed the connection only on the last three
  - When the miner hung up, the proxy's side stayed open (CLOSE-WAIT) until Go's garbage collector closed it. Health checks that connect and hang up every few seconds left such sockets behind on the pool hosts
  - A line that was too long stopped the reading but kept the connection open and the session in the list, so the proxy went on sending that client new jobs
- `proxy/stratum_test.go`: after a login, a hang-up, a line that is too long and a request that is not JSON each end with the proxy closing the connection and dropping the session (the first two failed before this fix)

#### API: Proxies That Stopped Writing Their State Drop Out - December 9, 2026

- **`/api/stats` no longer lists a proxy that has not written its state for 10 minutes** (it writes it every few seconds). The state of an instance that was stopped or renamed stayed in Redis for ever, and the website shows the height and difficulty of whichever node comes first in the list, so it could show a stale height. `storage/redis_test.go` covers it

#### Payouts: A Failed Read of the Pool Balance Ends the Round Instead of Halting - December 8, 2026

- **Payouts no longer halt when the node cannot tell the pool's balance**: before each payment the module reads the pool account's balance with `eth_getBalance`. When that request failed (the node restarting or briefly unreachable), the module set its `halt` flag, and every later round only logged "Payments suspended due to last critical error" until the process was restarted
  - Nothing is locked or debited before that read, so the round now ends there and the next round reads the balance again, as it already did when the node had too few peers or the pool account was locked
  - A balance that is too low for the payment still halts payouts, and so do errors once a payment has started (locking, debiting, sending, writing the payment)
  - `payouts/payer_test.go`: a round whose balance read fails sends and locks nothing and does not halt, and the next round pays

#### Payouts: Payee Address Check and a Limit on the Wait for a Receipt - December 7, 2026

- **A payout no longer waits for ever for a transaction that is not mined**: after sending a payment the module looked its receipt up every 5 seconds without a limit. A transaction the network had dropped is never mined, so the module stayed in that loop until the process was restarted and no other miner was paid in the meantime
  - The wait ends after `payouts.receiptTimeout`, a new optional setting (a duration such as `"30m"`; 30 minutes if left out, so existing configs need no change)
  - When it ends, the payout round ends too, so that no further transaction is sent on top of one that may never be mined, and the miners that are left are paid in the next round. Payouts are not halted and nothing stays locked: the payment was already written with its TX hash. The log names the transaction to check; see "Transaction Didn't Confirm" in `docs/PAYOUTS.md`
- **A payee that is not an address is skipped**: the logins are read back from Redis and were passed to `eth_sendTransaction` as they were. Each one is now checked before anything is locked, debited or sent (`0x` and 40 hex digits, not the zero address); a login that fails is logged and left untouched, and the other miners are still paid
- `payouts/payer_test.go` runs payout rounds against a fake node and Redis: payment, skipped payees, a transaction that is never mined, a transaction the node refuses (halt and `RESOLVE_PAYOUT`), a node that is not ready

#### HTTP Server Timeouts - December 7, 2026

- **The HTTP mining endpoint and the API close connections that stall**: neither server had a read, write or idle timeout (the API used `http.ListenAndServe`), so a client that sent its request a byte at a time, or never read the reply, held its connection open for as long as it liked (Slowloris)
  - Both now set `ReadHeaderTimeout` 10s, `ReadTimeout` 30s, `WriteTimeout` 60s and `IdleTimeout` 120s. A miner's request is a few hundred bytes and answered at once, so mining is not affected; the idle limit is longer than a reverse proxy's keep-alive, so the proxy closes its connections first
  - Stratum is unchanged (it has its own `stratum.timeout`)

#### The Pending Block Is Read for New Work Only - December 1, 2026

- **Problem**: every `blockRefreshInterval` (120 ms) each proxy asked the node for the pending block (`eth_getBlockByNumber("pending")`) before it asked for work, and threw the block away whenever the work had not changed. Open-virbicoin logs the warning "`Pending` is deprecated and may be removed in future versions." for each such request: three proxies on one host wrote about 24 lines a second, and a 500 MB journal kept less than a day.
- **Fix**: the proxy asks `eth_getWork` first and reads the pending block only when the work changed. The height of a job comes from the block number in the work (its fourth item, given by both Gvbc and Ovbc), which belongs to that header; the pending block came from a second request, after which a new block may have arrived. Without that item the pending block's height is used as before.
- `proxy/blocks_test.go` runs the template refresh against a fake node.

#### Unlocker Stops After a Brief Outage - November 30, 2026

- **The block unlocker no longer halts when the node or Redis is briefly unreachable**: any error, including the reads at the start of a round, set the unlocker's `halt` flag, and it then only logged "Unlocking suspended" every round until the process was restarted
  - On November 28, 2026 the pool's Redis host was rebooted; the unlocker's next read got `broken pipe` and no block was unlocked or credited for two and a half days, until the unlocker was restarted on November 30
  - Errors while reading the chain height, the candidate or immature block lists, or blocks and uncles from the node are now logged and retried in the next round. Nothing is written before those reads, so a retry cannot apply anything twice
  - Bad block data (`handleBlock` / `handleUncle`) and failed writes still halt the unlocker, as before

#### Share Verification Cost - November 24, 2026

- **Ethash cache built once per epoch**: `verifyBlock` regenerated the ethash verification cache (about 30 MB) for every submitted share, and twice for a share that was also checked against the block target, which cost about one second of CPU each time
  - The cache is now generated once per epoch and shared by all shares; later verifications take a few milliseconds
  - A block solution is verified before it is submitted, and shares from one stratum connection are verified one after another, so this time delayed every block submission. On mainnet, the pool's recent blocks (immature and matured on November 24, 2026) were submitted a median of 24 s (blocks that stayed canonical) and 41 s (blocks that became uncles) after work on that height began, and 129 of 141 uncles were submitted after the network had already moved to the next height. 74–81% of those blocks were uncles, and network-wide uncle counts have been about one per block since November 12, 2026
  - The two most recent epochs are kept in memory (about 60 MB)
  - Added `proxy/miner_test.go`, which checks the seals of two mainnet blocks on either side of the first epoch boundary

#### ARM64 / CGO-Free Build Fix - July 2, 2026

- **btcec Downgrade**: `go build` failed on hosts without a C toolchain (e.g. ARM64 VPS)
  because a bulk dependency update pulled `btcsuite/btcd/btcec/v2 v2.5.0`, whose
  `SignCompact` API is incompatible with go-ethereum 1.10.x's CGO-free signer
  (`signature_nocgo.go`). Pinned back to v2.2.0, the version go-ethereum 1.10.x expects
- **CGO_ENABLED=0 Everywhere**: Makefile and CI/release workflows now build with
  `CGO_ENABLED=0` (the pool is pure Go since the ethash removal), so the CGO-free code
  path is exercised in CI and cross-compilation no longer needs a C toolchain

#### OpenEthereum-Based Client (Ovbc) Compatibility - July 2, 2026

- **Pending Block Number Fallback**: Pool no longer fails to get the blockchain height from
  OpenEthereum-based clients (e.g. [open-virbicoin](https://github.com/virbicoin/open-virbicoin)/Ovbc),
  which return `null` for a pending block's number per the JSON-RPC spec
  - New `GetBlockNumber()` (`eth_blockNumber`) and `GetPendingBlockNumber()` RPC helpers:
    when the pending block number is missing, they fall back to the latest block height + 1
  - Proxy block polling (`fetchPendingBlock`) applies the same fallback inline without an
    extra RPC round-trip
  - Block unlocker now uses `GetPendingBlockNumber()` instead of manual hex parsing and no
    longer dereferences a nil pending-block reply (previously a potential panic)
- Faucet statistics showing negative "Total Sent" value (-9.18674407 VBC) due to int64 overflow

#### Internationalization (i18n) - January 11, 2026

- **Multi-language Support**: Added support for English, Japanese, and Chinese
  - `messages/en.json` - English translations
  - `messages/ja.json` - Japanese translations (日本語)
  - `messages/zh.json` - Chinese translations (中文)
- **Language Switcher Component**: Dropdown in header to switch languages
  - Auto-detects browser language on first visit
  - Persists language preference in localStorage
  - Shows flag icons for each language
- **I18nProvider**: Client-side translation context provider
  - `useTranslation()` hook for accessing translations
  - Dynamic message loading per locale
- **Translated Components**:
  - Header navigation
  - Footer
  - TimeAgo (relative time)
  - AccountTabs (Workers & Payments)
  - WorkerStatusGrid
  - HomePageClient (dashboard quick links)
  - DashboardStats (pool/network/info statistics)
  - MinerLeaderboard (top miners)
  - AccountLookupForm (check mining stats)
  - BlocksTable (blocks list)
  - PaymentsTable (payments list)
  - BlocksTabs (matured/immature/pending tabs)
  - BlocksLayout (blocks page header)
  - MinersPage (miners list page)
  - PaymentsPage (payments page)
  - BlocksPage (blocks page)

### Fixed

#### Bug Fixes - January 11, 2026

1. **TimeAgo Component Timestamp Normalization**
   - Fixed timestamp display showing year 57999 instead of correct date
   - Added automatic detection of seconds vs milliseconds timestamps
   - Timestamps > 1e12 are treated as milliseconds, otherwise converted from seconds
   - Affected components: `TimeAgo.tsx`, `WorkerStatusGrid.tsx`

2. **WorkerStatusGrid Double Conversion Fix**
   - Removed redundant timestamp conversion that caused double multiplication
   - Now delegates timestamp normalization to `TimeAgo` component

### Changed

#### Frontend - January 11, 2026

- **Footer**: Pool address now links to block explorer
  - Uses `config.json` settings: `pool.address` + `links.explorer`
  - Falls back to plain text if explorer URL not configured
  - Added hover effect and underline for link styling

### Security

#### Security Fixes Implemented - January 10, 2026

Based on the comprehensive security audit, the following fixes have been implemented:

**🔴 Critical Fixes:**

1. **Command Injection Prevention** (Backend)
   - Added `IsValidIPAddress()` function in `util/util.go` using Go's `net.ParseIP()`
   - Updated `doBan()` in `policy/policy.go` to validate IP format before execution
   - Changed shell string execution to direct argument passing in `exec.Command()`

2. **Sensitive Configuration** (Documented)
   - Added documentation for using environment variables
   - Updated deployment checklist

**🟠 High Fixes:**

1. **CORS Strictification** (Frontend)
   - Replaced `Access-Control-Allow-Origin: *` with explicit origin whitelist
   - Added `getAllowedOrigin()` function for origin validation
   - Development mode allows localhost origins only

2. **Error Message Sanitization** (Frontend)
   - Internal error details now hidden in production
   - Only generic error messages returned to clients
   - Full details still logged server-side

3. **Hostname Non-Disclosure** (Frontend)
   - Removed `os.hostname()` from health endpoint response

**🟡 Medium Fixes:**

1. **Content Security Policy** (Frontend)
   - Added comprehensive CSP headers in `next.config.ts`
   - `X-Frame-Options: DENY` - Prevents clickjacking
   - `X-Content-Type-Options: nosniff` - Prevents MIME sniffing
   - `Referrer-Policy: strict-origin-when-cross-origin`
   - `Permissions-Policy` - Disables unused browser features
   - `Strict-Transport-Security` - HSTS in production

2. **Address Validation Enhancement** (Frontend)
   - Added `isValidEthereumAddress()` - Strict regex validation
   - Added `sanitizeAddress()` - XSS prevention
   - Invalid addresses now show dedicated error page
   - URL parameters validated before API calls

**Files Modified:**
- `util/util.go` - Added `IsValidIPAddress()` function
- `policy/policy.go` - Secured `doBan()` function
- `www/next.config.ts` - Added security headers
- `www/src/app/api/[...slug]/route.ts` - CORS and error handling
- `www/src/app/api/stats/route.ts` - Error sanitization
- `www/src/app/health/route.ts` - Removed hostname
- `www/src/lib/formatters.ts` - Address validation functions
- `www/src/app/account/[address]/page.tsx` - Address validation UI
- `www/src/components/AccountLookupForm.tsx` - Input validation

#### Security Audit - January 10, 2026

A comprehensive security audit was conducted covering both backend (Go) and frontend (Next.js) components.

**Summary**: 42 findings identified (2 Critical, 6 High, 13 Medium, 11 Low, 10 Info)

**Critical Findings**:
1. ✅ Command injection risk in IP banning system - **FIXED**
2. ⚠️ Plaintext storage of sensitive configuration - recommend environment variables

**High Findings**:
1. ⚠️ X-Forwarded-For header spoofing vulnerability - Documented mitigation
2. ⚠️ No authentication on API endpoints - By design for public pool
3. ⚠️ No TLS/HTTPS encryption by default - Use reverse proxy
4. ⚠️ Empty Redis password by default - Documented in checklist
5. ✅ Overly permissive CORS settings (frontend) - **FIXED**
6. ⚠️ RPC endpoint exposure to client (frontend) - Use proxy RPC

**Documentation Updates**:
- [docs/SECURITY.md](docs/SECURITY.md) - Added full audit report with 30+ findings
- [README.md](README.md) - Updated security section with audit summary
- [www/README.md](www/README.md) - Added security audit summary and recommendations
- [docs/POLICIES.md](docs/POLICIES.md) - Added security warning for IP banning
- [docs/PAYOUTS.md](docs/PAYOUTS.md) - Added security notes for payout operations

**Dependency Audit**:
- Frontend (npm): 0 vulnerabilities found
- Backend (Go): Recommend upgrading `gopkg.in/redis.v3` to `github.com/go-redis/redis/v9`

### Changed

#### Frontend - January 10, 2026

- **Footer**: Added Explorer and Network Stats links with icons
- **Footer**: Removed Bitcoin icon orange color, using default gray
- **Footer**: Reorganized link order: GitHub | Pool Address | X Bitcointalk Discord Telegram | Explorer Network
- **Header Navigation**: Reorganized navigation order
  - Desktop/Mobile: Blocks → Miners → Payments → Calculator → Help → About
  - Removed "Home" link (logo links to home)
  - Changed "Pool Blocks" to "Blocks" with badge count
  - Miners shows badge with active miner count

### Added

#### Frontend Components - January 2026

- **MinerLeaderboard**: Top miners ranking display with gold/silver/bronze badges
- **SocialShare**: Social media sharing (X, Telegram, Reddit) with copy link
- **AutoRefreshSettings**: Configurable auto-refresh intervals (5-60 seconds)
- **ThemeToggle**: Dark/light/system theme toggle
- **NotificationCenter**: In-app notification management with read/unread states
- **EarningsProjection**: Mining earnings calculator (hourly/daily/weekly/monthly/yearly)
- **NetworkStatus**: Network connection status display
- **HashrateAlert**: Hashrate threshold alerts with customizable settings
- **WorkerStatusGrid**: Worker status visualization grid

#### Configuration

- Single `config.json` for all frontend settings
- Coin-agnostic configuration support
- Multi-region pool server support

## [1.0.0] - 2026-01-01

### Added

- Initial release of open-virbicoin-pool
- Modern Next.js 16 frontend with App Router
- Tailwind CSS 4 styling
- Real-time pool statistics with SWR
- Miner dashboard with worker tracking
- Block explorer (matured/immature/pending)
- Payment history display
- Mining calculator
- API proxy with security features
- Redis-based rate limiting
- IP banning with ipset integration
- Stratum mining support
- JSON-RPC API

### Security

- API whitelist validation
- Path traversal prevention
- Suspicious pattern blocking
- Connection rate limiting

---

*For security vulnerabilities, please email security@virbicoin.com - do not open public issues.*
