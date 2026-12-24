<p align="center">
  <img src="https://raw.githubusercontent.com/virbicoin/vbc-stats/main/public/VBC.svg" alt="VirBiCoin Logo" width="120" height="120">
</p>

<h1 align="center">VBC Pool</h1>

<p align="center">
  <strong>Open Source Ethereum-Compatible Mining Pool for VirBiCoin</strong>
</p>

<p align="center">
  <a href="https://pool.virbicoin.com">
    <img src="https://img.shields.io/badge/Pool-pool.virbicoin.com-cyan?style=for-the-badge&logo=google-chrome&logoColor=white" alt="Pool">
  </a>
  <a href="https://explorer.virbicoin.com">
    <img src="https://img.shields.io/badge/Explorer-Live-green?style=for-the-badge&logo=ethereum&logoColor=white" alt="Explorer">
  </a>
  <a href="https://discord.virbicoin.com">
    <img src="https://img.shields.io/badge/Discord-Join-5865F2?style=for-the-badge&logo=discord&logoColor=white" alt="Discord">
  </a>
</p>

<p align="center">
  <a href="https://github.com/virbicoin/vbc-pool/actions/workflows/go.yml">
    <img src="https://img.shields.io/github/actions/workflow/status/virbicoin/vbc-pool/go.yml?style=flat-square&label=CI" alt="CI">
  </a>
  <a href="https://goreportcard.com/report/github.com/virbicoin/vbc-pool">
    <img src="https://img.shields.io/badge/Go_Report-A+-brightgreen?style=flat-square&logo=go&logoColor=white" alt="Go Report">
  </a>
  <a href="https://pkg.go.dev/github.com/virbicoin/vbc-pool">
    <img src="https://img.shields.io/badge/Go_Reference-pkg.go.dev-007D9C?style=flat-square&logo=go&logoColor=white" alt="Go Reference">
  </a>
  <img src="https://img.shields.io/badge/Go-≥1.22-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go">
  <img src="https://img.shields.io/badge/Next.js-16-black?style=flat-square&logo=next.js" alt="Next.js">
  <img src="https://img.shields.io/badge/License-GPL--3.0-blue?style=flat-square" alt="License: GPL-3.0">
</p>

---

![Miner's stats page](https://github.com/user-attachments/assets/4c88b87f-a9da-4dde-9efc-8e95a16f697b)

### Features

**This pool is being further developed to provide an easy to use pool for VirBiCOin miners. This software is functional however an optimised release of the pool is expected soon. Testing and bug submissions are welcome!**

* Support for HTTP and Stratum mining
* Detailed block stats with luck percentage and full reward
* Failover gvbc instances: gvbc high availability built in
* Modern beautiful Next.js frontend with multi-language support (English, Japanese, Chinese)
* Separate stats for workers: can highlight timed-out workers so miners can perform maintenance of rigs
* JSON-API for stats
* 🧮 Mining calculator with 80+ GPU presets (NVIDIA RTX 3000/4000/5000, AMD Radeon RX 6000/7000, Intel Arc, Pro series)
* 🚰 Faucet service for distributing free test coins (with MetaMask integration, Redis-persistent statistics)
#### Proxies

* [Ether-Proxy](https://github.com/sammy007/ether-proxy) HTTP proxy with web interface
* [Stratum Proxy](https://github.com/Atrides/eth-proxy) for Ethereum

### Building on Linux

Dependencies:

  * go >= 1.9 (version 1.22.12 works for me)
  * gvbc or ovbc (open-virbicoin)
  * redis-server >= 2.8.0
  * nodejs >= 16 LTS
  * nginx

**I highly recommend to use Ubuntu 16.04 LTS or higher.**

First install  [go-virbicoin](https://github.com/virbicoin/go-virbicoin/wiki/Installing-Gvbc).

Clone & compile:

    git config --global http.https://gopkg.in.followRedirects true
    git clone https://github.com/virbicoin/vbc-pool.git
    cd vbc-pool
    go build

The default binary name is `vbc-pool`. Existing deployments that still reference
the legacy binary name (e.g. a systemd unit running `open-virbicoin-pool`) can keep
it by building with:

    go build -o open-virbicoin-pool

Install redis-server.

### Running Pool

    ./build/bin/vbc-pool config.json

You can use Ubuntu upstart - check for sample config in <code>upstart.conf</code>.

### Building Frontend

Install nodejs. I suggest using LTS version >= 4.x from https://github.com/nodesource/distributions or from your Linux distribution or simply install nodejs on Ubuntu Xenial 16.04.

The frontend is a Next.js application that polls the pool API to render miner stats.

    cd www

Copy <code>config.json.example</code> to <code>config.json</code> and configure for your coin:

```json
{
  "coin": {
    "name": "YourCoin",
    "symbol": "YCN"
  },
  "pool": {
    "name": {
      "en": "YourCoin Pool",
      "ja": "YourCoin プール",
      "zh": "YourCoin 矿池"
    },
    "description": {
      "en": "Official Mining Pool",
      "ja": "公式マイニングプール",
      "zh": "官方矿池"
    }
  },
  "api": {
    "baseUrl": "https://api.example.com"
  },
  "servers": [...]
}
```

**Note**: `pool.name`, `pool.description`, and `announcements[].title/message` support localization by providing an object with locale keys (`en`, `ja`, `zh`).

See <code>config.json.virbicoin</code> for a complete example.

    npm install
    npm run build
    npm run start

Configure nginx to serve API on <code>/api</code> subdirectory.
Configure nginx to reverse proxy on<code>http://localhost:3000</code> as website.

#### Serving API using nginx

Create an upstream for API:

    upstream api {
        server 127.0.0.1:8080;
    }

and add this setting after <code>location /</code>:

    location /api {
        proxy_pass http://api;
    }

#### Customization

You can customize the layout using built-in web server with live reload:

    npm run dev

**Don't use built-in web server in production**.

Check out <code>www/app</code> directory and edit these templates
in order to customise the frontend.

### Security

We take security seriously. See [docs/SECURITY.md](docs/SECURITY.md) for comprehensive security documentation.

#### Latest Security Audit (January 2026)

| Severity | Count | Fixed |
|----------|-------|-------|
| 🔴 Critical | 2 | 2 |
| 🟠 High | 6 | 4 |
| 🟡 Medium | 13 | 6 |
| 🟢 Low | 11 | 3 |
| ℹ️ Info | 10 | - |

**Key Findings & Status:**
*   ✅ **Command Injection Risk**: IP validation added to banning system - *Fixed*
*   ✅ **CORS Strictification**: Origin whitelist implemented - *Fixed*
*   ✅ **Security Headers**: CSP, X-Frame-Options, HSTS added - *Fixed*
*   ✅ **Faucet Security**: IP spoofing protection, request size limits - *Fixed*
*   ✅ **HTTP Server Timeouts**: the mining and API servers close stalled connections (Slowloris) - *Fixed*
*   ✅ **Payout Address Validation**: payees are checked again before anything is sent - *Fixed*
*   ⚠️ **No TLS by Default**: Deploy behind reverse proxy with TLS - *Documented*
*   ✅ **Frontend npm audit**: 0 vulnerabilities found

#### Documentation
*   [docs/SECURITY.md](docs/SECURITY.md) - Comprehensive security guide
*   [docs/FAUCET.md](docs/FAUCET.md) - Faucet setup and configuration
*   [docs/CALCULATOR.md](docs/CALCULATOR.md) - Mining calculator with GPU database
*   [docs/PAYOUTS.md](docs/PAYOUTS.md) - Payout system documentation
*   [docs/STRATUM.md](docs/STRATUM.md) - Stratum protocol details
*   [docs/POLICIES.md](docs/POLICIES.md) - Policy configuration
*   [www/README.md](www/README.md) - Frontend documentation

#### Dependency Security
*   **Frontend (`www`)**: Audited January 10, 2026 - **0 vulnerabilities** found
*   **Backend (Go)**: Uses standard library and well-maintained packages
    * The Redis client is `github.com/redis/go-redis/v9` (it replaced `gopkg.in/redis.v3` in December 2026)
*   Run `npm audit` (frontend) and review Go dependencies regularly

#### Reporting Vulnerabilities
If you find a security vulnerability, please **do not open a public issue**. Instead:
- Email: security@virbicoin.com
- Or contact the repository owner directly

#### Backend Security Features
*   **IP Banning**: Configurable via `ipset` integration for firewall-level blocking
*   **Rate Limiting**: Connection limits with grace period and progressive increase
*   **Invalid Share Detection**: Automatic banning after threshold of invalid shares
*   **Malformed Request Protection**: Limits on malformed requests before ban

#### Frontend Security Features
*   **API Proxy**: All requests proxied through Next.js to hide backend infrastructure
*   **Whitelist Validation**: Pool IDs and API paths validated against explicit lists
*   **Path Traversal Prevention**: Sanitization prevents `../` attacks
*   **Suspicious Pattern Blocking**: Detects command injection, XSS, protocol smuggling
*   **Rate Limiting**: 100 requests/minute/IP with automatic cleanup

#### Production Deployment Checklist
- [ ] Read [docs/SECURITY.md](docs/SECURITY.md) completely
- [ ] Change all default passwords in `config.json`
- [ ] Set strong Redis password (not empty)
- [ ] Never expose Redis to public network
- [ ] Configure `poolFeeAddress` before enabling payouts
- [ ] Run behind reverse proxy (nginx) with TLS
- [ ] Enable `banning` in production for DDoS protection
- [ ] Set `behindReverseProxy: true` if using nginx/CloudFlare
- [ ] Restrict CORS to specific origins in production
- [ ] Validate IP address format before banning operations

### Configuration

Configuration is actually simple, just read it twice and think twice before changing defaults.

**Don't copy config directly from this manual. Use the example config from the package,
otherwise you will get errors on start because of JSON comments.**

```javascript
{
  // Set to the number of CPU cores of your server
  "threads": 2,
  // Prefix for keys in redis store
  "coin": "vbc",
  // Give unique name to each instance
  "name": "main",

  "proxy": {
    "enabled": true,

    // Bind HTTP mining endpoint to this IP:PORT
    "listen": "0.0.0.0:8888",

    // Allow only this header and body size of HTTP request from miners
    "limitHeadersSize": 1024,
    "limitBodySize": 256,

    /* Set to true if you are behind CloudFlare (not recommended) or behind http-reverse
      proxy to enable IP detection from X-Forwarded-For header.
      Advanced users only. It's tricky to make it right and secure.
    */
    "behindReverseProxy": false,

    // Stratum mining endpoint
    "stratum": {
      "enabled": true,
      // Bind stratum mining socket to this IP:PORT
      "listen": "0.0.0.0:8008",
      "timeout": "120s",
      "maxConn": 8192
    },

    // Try to get new job from geth in this interval
    "blockRefreshInterval": "120ms",
    "stateUpdateInterval": "3s",
    // Require this share difficulty from miners
    "difficulty": 2000000000,

    /* Reply error to miner instead of job if redis is unavailable.
      Should save electricity to miners if pool is sick and they didn't set up failovers.
    */
    "healthCheck": true,
    // Mark pool sick after this number of redis failures.
    "maxFails": 100,
    // TTL for workers stats, usually should be equal to large hashrate window from API section
    "hashrateExpiration": "3h",

    "policy": {
      "workers": 8,
      "resetInterval": "60m",
      "refreshInterval": "1m",

      "banning": {
        "enabled": false,
        /* Name of ipset for banning.
        Check http://ipset.netfilter.org/ documentation.
        */
        "ipset": "blacklist",
        // Remove ban after this amount of time
        "timeout": 1800,
        // Percent of invalid shares from all shares to ban miner
        "invalidPercent": 30,
        // Check after after miner submitted this number of shares
        "checkThreshold": 30,
        // Bad miner after this number of malformed requests
        "malformedLimit": 5
      },
      // Connection rate limit
      "limits": {
        "enabled": false,
        // Number of initial connections
        "limit": 30,
        "grace": "5m",
        // Increase allowed number of connections on each valid share
        "limitJump": 10
      }
    }
  },

  // Provides JSON data for frontend which is static website
  "api": {
    "enabled": true,
    "listen": "0.0.0.0:8080",
    // Collect miners stats (hashrate, ...) in this interval
    "statsCollectInterval": "5s",
    // Purge stale stats interval
    "purgeInterval": "10m",
    // Fast hashrate estimation window for each miner from it's shares
    "hashrateWindow": "30m",
    // Long and precise hashrate from shares, 3h is cool, keep it
    "hashrateLargeWindow": "3h",
    // Collect stats for shares/diff ratio for this number of blocks
    "luckWindow": [64, 128, 256],
    // Max number of payments to display in frontend
    "payments": 50,
    // Max numbers of blocks to display in frontend
    "blocks": 50,

    /* If you are running API node on a different server where this module
      is reading data from redis writeable slave, you must run an api instance with this option enabled in order to purge hashrate stats from main redis node.
      Only redis writeable slave will work properly if you are distributing using redis slaves.
      Very advanced. Usually all modules should share same redis instance.
    */
    "purgeOnly": false
  },

  // Check health of each geth node in this interval
  "upstreamCheckInterval": "5s",

  /* List of geth nodes to poll for new jobs. Pool will try to get work from
    first alive one and check in background for failed to back up.
    Current block template of the pool is always cached in RAM indeed.
  */
  "upstream": [
    {
      "name": "main",
      "url": "http://127.0.0.1:8329",
      "timeout": "10s"
    },
    {
      "name": "backup",
      "url": "http://127.0.0.2:8329",
      "timeout": "10s"
    }
  ],

  // This is standard redis connection options
  "redis": {
    // Where your redis instance is listening for commands
    "endpoint": "127.0.0.1:6379",
    "poolSize": 10,
    "database": 0,
    "password": ""
  },

  // This module periodically remits ether to miners
  "unlocker": {
    "enabled": false,
    // Pool fee percentage
    "poolFee": 1.0,
    // Pool fees beneficiary address (leave it blank to disable fee withdrawals)
    "poolFeeAddress": "",
    // Donate 10% from pool fees to developers
    "donate": true,
    // Unlock only if this number of blocks mined back
    "depth": 120,
    // Simply don't touch this option
    "immatureDepth": 20,
    // Keep mined transaction fees as pool fees
    "keepTxFees": false,
    // Run unlocker in this interval
    "interval": "10m",
    // Geth instance node rpc endpoint for unlocking blocks
    "daemon": "http://127.0.0.1:8329",
    // Rise error if can't reach geth in this amount of time
    "timeout": "10s"
  },

  // Pay out miners using this module
  "payouts": {
    "enabled": false,
    // Require minimum number of peers on node
    "requirePeers": 25,
    // Run payouts in this interval
    "interval": "12h",
    // Geth instance node rpc endpoint for payouts processing
    "daemon": "http://127.0.0.1:8329",
    // Rise error if can't reach geth in this amount of time
    "timeout": "10s",
    // Address with pool balance
    "address": "0x0",
    // Let geth to determine gas and gasPrice
    "autoGas": true,
    // Gas amount and price for payout tx (advanced users only)
    "gas": "21000",
    "gasPrice": "50000000000",
    // Send payment only if miner's balance is >= 0.5 Ether
    "threshold": 500000000,
    // Perform BGSAVE on Redis after successful payouts session
    "bgsave": false,
    /* Stop waiting for a payout tx to be mined after this amount of time and end the round.
      Optional, 30m if left out. See "Transaction Didn't Confirm" in docs/PAYOUTS.md.
    */
    "receiptTimeout": "30m"
  }
}
```

If you are distributing your pool deployment to several servers or processes,
create several configs and disable unneeded modules on each server. (Advanced users)

I recommend this deployment strategy:

* Mining instance - 1x (it depends, you can run one node for EU, one for US, one for Asia)
* Unlocker and payouts instance - 1x each (strict!)
* API instance - 1x

#### Several ports in one process

One mining instance can serve several ports, each with its own share difficulty, instead of one
process and one config file per port. List them in `proxy.ports`, which replaces `listen`,
`difficulty` and `stratum.listen` (those describe a single port, and a config with both is refused):

```javascript
  "proxy": {
    "enabled": true,
    // Each port: the share difficulty its miners work to, its stratum address, its HTTP mining
    // address. Leave out the address a port does not need, but give it at least one.
    "ports": [
      { "difficulty": 2000000000,  "stratum": "0.0.0.0:8002", "http": "0.0.0.0:8882" },
      { "difficulty": 44000000000, "stratum": "0.0.0.0:8004", "http": "0.0.0.0:8884" },
      { "difficulty": 99000000000, "stratum": "0.0.0.0:8009", "http": "0.0.0.0:8889" }
    ],
    // Settings of every stratum port (maxConn counts for each port)
    "stratum": {
      "enabled": true,
      "timeout": "120s",
      "maxConn": 8192
    },
    ...
  }
```

The ports share one connection to the node, one Redis connection pool and one policy (bans and
connection limits). Every port gets new work at the same moment, each with its own share target, and
a share is checked against, and credited with, the difficulty of the port the miner came in on.

While the network's difficulty is below a port's, that port gives the block's share target instead,
and checks and credits its shares at the block's difficulty. A miner sends only the solutions that
meet its target, so a target above the block's would keep back every block solution between the two.

`name` is per process. The API leaves out a process that has not written its state for 10 minutes,
so the state of an instance that was renamed or stopped drops out by itself.

#### Redis with a standby (Sentinel)

Instead of a fixed `endpoint`, the pool can ask [Redis Sentinel](https://redis.io/docs/latest/operate/oss_and_stack/management/sentinel/)
where the master is, and follow it when Sentinel promotes a replica:

```javascript
  "redis": {
    "password": "<the master's password>",
    "database": 0,
    "poolSize": 10,
    "sentinel": {
      // The master's name in the Sentinels' configuration (sentinel monitor <name> ...)
      "name": "vbc-pool",
      // The Sentinels to ask
      "nodes": ["10.0.0.11:26379", "10.0.0.12:26379", "10.0.0.13:26379"],
      // The Sentinels' own password (their requirepass), if they have one
      "password": "<the Sentinels' password>",
      // Optional: a host Sentinel reports -> a host this server can reach
      "addressMap": { "10.0.0.11": "198.51.100.11", "10.0.0.12": "198.51.100.12" }
    }
  },
```

`endpoint` is ignored when `sentinel` is set. When Sentinel promotes a replica, the pool drops its
connections to the old master and opens new ones to the new master; a command that was under way
fails once (nothing is sent twice), as it would if Redis restarted. `addressMap` is for Redis hosts
that replicate over a private network: Sentinel reports their private addresses, and a pool host
elsewhere maps them to addresses it can reach. Hosts that are not in the map are dialed as reported.
Run three Sentinels on separate hosts with a quorum of 2, so that one host going down still leaves
two to agree on the failover.

The pool can be given a Redis password before the servers have one: with Redis 6 or later it logs
in with `HELLO 2 AUTH default <password>`, which a server without a password accepts as well. Give
the password to the pool and restart it, then set it on the servers (`CONFIG SET requirepass ...`,
then `CONFIG REWRITE`); connections that are already open stay logged in. A replica needs
`masteruser default` and `masterauth` before its master gets the password.

### Notes

* Unlocking and payouts are sequential, 1st tx go, 2nd waiting for 1st to confirm and so on. You can disable that in code. Carefully read `docs/PAYOUTS.md`.
* A payout is one signed transaction, kept in Redis from the debit until it is settled. A payouts module that stops at any point, or is started again, goes on with that transaction: nobody is paid twice and no payment is lost. A payment is written as paid once its tx is mined and has not failed.
* A payout tx that is mined but failed (the payee is a contract that refuses the coins) pays nobody. Its amount goes back to the miner's balance once the tx is 30 blocks deep, and that payee is skipped until the module is restarted.
* A payout tx that is not mined within `receiptTimeout` (30 minutes by default) ends the payout round instead of blocking it for ever. The next rounds look that tx up first, hand it to the node again if the node dropped it, and pay nobody until it is mined; the payees that are left are paid in the first round after. See "Transaction Didn't Confirm" in `docs/PAYOUTS.md`.
* `RESOLVE_PAYOUT=1` settles a payout under way by its transaction in the chain: it credits back only a payout whose tx failed or can no longer be mined.
* A payee whose login is not a valid address (or is the zero address) is skipped and logged; nothing is sent, locked or debited for it.
* The unlocker retries in its next round when it cannot read the chain height, its block lists or blocks from the node (for example while Redis or the node restarts). It still **halts on bad block data or a failed write**: check everything and restart it. Started again, it credits no round a second time.
* **Payouts halt when the pool account holds less than the amount of a payment.** When it holds the amount and not the gas on top, nothing is locked or debited, the round ends, and the next round looks again. An error of Redis or of the node during a payment also ends the round only, and the next round goes on from what is in Redis.
* Run one unlocker and one payouts process. A second one of either credits and pays nothing twice, but the two get in each other's way.
* You must restart module if you see errors with the word *suspended*.
* Don't run payouts and unlocker modules as part of mining node. Create separate configs for both, launch independently and make sure you have a single instance of each module running.
* If `poolFeeAddress` is not specified all pool profit will remain on coinbase address. If it specified, make sure to periodically send some dust back required for payments.

### Alternative VirBiCoin Implementations

This pool supports [open-virbicoin (Ovbc)](https://github.com/virbicoin/open-virbicoin), the OpenEthereum-based Rust client, as an upstream node. OpenEthereum-based clients return `null` for a pending block's number per the JSON-RPC spec; in that case the pool automatically falls back to the latest block height + 1. Mining and block unlocking are supported, but payouts against Ovbc are not battle-tested yet — running the payouts module against a Gvbc ([go-virbicoin](https://github.com/virbicoin/go-virbicoin)) node is recommended.

### Credits

Made by sammy007. Licensed under GPLv3.

#### Contributors

[Alex Leverington](https://github.com/subtly)

### Donations

ETH/ETC: 0xb85150eb365e7df0941f0cf08235f987ba91506a

![](https://cdn.pbrd.co/images/GP5tI1D.png)

Highly appreciated.
