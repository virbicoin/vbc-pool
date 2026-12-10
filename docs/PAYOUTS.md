**First of all make sure your Redis instance and backups are configured properly http://redis.io/topics/persistence.**

> ⚠️ **Security Note**: Payout operations involve real cryptocurrency transfers. See [SECURITY.md](SECURITY.md) for security best practices including:
> - Set a strong Redis password (never leave empty)
> - Run payouts module on a separate, secured server
> - Never expose Redis to public networks
> - Validate addresses before sending transactions

Keep in mind that pool maintains all balances in **Shannon**.

# Processing and Resolving Payouts

**You MUST run payouts module in a separate process**, ideally don't run it as daemon and process payouts 2-3 times per day and watch how it goes. **You must configure logging**, otherwise it can lead to big problems.

Module will fetch accounts and sequentially process payouts.

For every account who reached minimal threshold:

* Check that the account's login is an address (`0x` and 40 hex digits) and not the zero address

An account that fails this check is skipped and named in the log (`Skipping payout of ... Shannon to "..."`). Nothing is sent, locked or deducted for it, its balance stays in Redis, and the other accounts are still paid.

* Check if we have enough peers on a node
* Check that account is unlocked

If any of checks fails, module will not even try to continue.

* Check if we have enough money for payout (should not happen under normal circumstances)

If the node cannot tell the pool's balance (it is restarting or unreachable), the round ends there, as for the checks above: nothing is locked or deducted, and the next round (after `interval`) reads the balance again. If the balance is too low for the payment, payouts halt.

* Lock payments

If payments can't be locked (another lock exist, usually after a failure) module will halt payouts.

* Deduct balance of a miner and log pending payment
* Submit a transaction to a node via `eth_sendTransaction`

**If transaction submission fails, payouts will remain locked and halted in erroneous state.**

If transaction submission was successful, we have a TX hash:

* Write this TX hash to a database
* Unlock payouts
* Wait until the transaction is mined, for at most `receiptTimeout` (`30m` if the option is left out)

If the transaction is not mined in that time, the payout round ends there, and the next rounds send nothing until it is mined: see [Transaction Didn't Confirm](#transaction-didnt-confirm).

And so on. Repeat for every account.

After payout session, payment module will perform `BGSAVE` (background saving) on Redis if you have enabled `bgsave` option.

## Resolving Failed Payments (automatic)

If your payout is not logged and not confirmed by the network you can resolve it automatically. You need to run payouts in maintenance mode by setting up `RESOLVE_PAYOUT=1` or `RESOLVE_PAYOUT=True` environment variable:

```bash
RESOLVE_PAYOUT=1 ./vbc-pool payouts.json
```

Payout module will fetch all rows from Redis with key `eth:payments:pending` and credit balance back to miners. Usually you will have only single entry there.

If you see `No pending payments to resolve` we have no data about failed debits.

If there was a debit operation performed which is not followed by actual money transfer (after `eth_sendTransaction` returned an error), you will likely see:

```
Will credit back following balances:
Address: 0xb85150eb365e7df0941f0cf08235f987ba91506a, Amount: 166798415 Shannon, 2016-05-11 08:14:34
```

followed by

```
Credited 166798415 Shannon back to 0xb85150eb365e7df0941f0cf08235f987ba91506a
```

Usually every maintenance run ends with following message and halt:

```
Payouts unlocked
Now you have to restart payouts module with RESOLVE_PAYOUT=0 for normal run
```

Unset `RESOLVE_PAYOUT=1` or run payouts with `RESOLVE_PAYOUT=0`.

## Resolving Failed Payment (manual)

You can perform manual maintenance using `geth` and `redis-cli` utilities.

### Check For Failed Transactions:

Perform the following command in a `redis-cli`:

```
ZREVRANGE "eth:payments:pending" 0 -1 WITHSCORES
```

Result will be like this:

> 1) "0xb85150eb365e7df0941f0cf08235f987ba91506a:25000000"

It's a pair of `LOGIN:AMOUNT`.

>2) "1462920526"

It's a `UNIXTIME`

### Manual Payment Submission

**Make sure there is no TX sent using block explorer. Skip this step if payment actually exist in a blockchain.**

```javascript
eth.sendTransaction({
  from: eth.coinbase,
  to: '0xb85150eb365e7df0941f0cf08235f987ba91506a',
  value: web3.toWei(25000000, 'shannon')
})

// => 0xe670ec64341771606e55d6b4ca35a1a6b75ee3d5145a99d05921026d1527331
```

**Write down tx hash**.

### Store Payment in Redis

Also usable for fixing missing payment entries.

```
ZADD "eth:payments:all" 1462920526 0xe670ec64341771606e55d6b4ca35a1a6b75ee3d5145a99d05921026d1527331:0xb85150eb365e7df0941f0cf08235f987ba91506a:25000000
```

```
ZADD "eth:payments:0xb85150eb365e7df0941f0cf08235f987ba91506a" 1462920526 0xe670ec64341771606e55d6b4ca35a1a6b75ee3d5145a99d05921026d1527331:25000000
```

### Delete Erroneous Payment Entry

```
ZREM "eth:payments:pending" "0xb85150eb365e7df0941f0cf08235f987ba91506a:25000000"
```

### Update Internal Stats

```
HINCRBY "eth:finances" pending -25000000
HINCRBY "eth:finances" paid 25000000
```

### Unlock Payouts

```
DEL "eth:payments:lock"
```

## Resolving Missing Payment Entries

If pool actually paid but didn't log transaction, scroll up to `Store Payment in Redis` section. You should have a transaction hash from block explorer.

## Transaction Didn't Confirm

The module waits for each payout transaction to be mined before it sends the next one, for at most `receiptTimeout` (a duration such as `"30m"`, which is also the value used when the option is left out of the config). When a transaction is not mined in that time, the log says:

```
Payout tx 0xe670...7331 for 0xb85150eb365e7df0941f0cf08235f987ba91506a, 166798415 Shannon, was not confirmed within 30m0s. It is recorded as paid: check the tx in a block explorer and see "Transaction Didn't Confirm" in docs/PAYOUTS.md. No further payouts until it is mined
```

The payout round ends there. Nothing is locked or pending: the payment was already written to Redis with its TX hash, exactly as for a transaction that was mined, and there is nothing for `RESOLVE_PAYOUT=1` to resolve.

The module remembers that transaction. Each following round (after `interval`) first asks the node about it (`eth_getTransactionReceipt`, then `eth_getTransactionByHash`), before it sends anything:

* **It was mined**: the round goes on and pays the accounts that are left. Nothing to do. The log says `Payout tx 0xe670...7331 for 0xb851..., 166798415 Shannon, which was not confirmed in time, is mined now: payouts go on`.
* **The node still holds it, unmined**: the round sends nothing, and the log says `... is still waiting to be mined: no payouts in this round, so that no tx waits behind it`. A transaction sent after it would take the next nonce and wait behind it, and every round would debit and write one more payment that is not made. Payouts are not halted: they go on by themselves once it is mined. If it waits for long, look at the node (its peers, and the transaction's gas price against what the network's miners take).
* **The node cannot be asked** (it is restarting or unreachable): the round sends nothing, and the next round asks again.
* **The node does not know it any more** (the network dropped it): payouts **halt**, and the log says `payout tx 0xe670...7331 for 0xb851..., 166798415 Shannon, was not mined and the node does not know it any more: the payee was debited but not paid. Payouts are halted: ...`. The miner was debited but not paid. A new transaction would take the dropped one's nonce, and would itself never be mined if the dropped one still is (from another node's pool), so nothing is sent until you have looked:
  * Look the TX hash up in a block explorer. If it is in a block after all, nothing is owed: just restart payouts.
  * If it is in no block, the miner was not paid. If you are sure, just repeat it manually (see `Manual Payment Submission`), you should have all the logs. The payment is already stored in Redis; do not credit the balance back as well. Then restart payouts.

The module keeps that transaction in memory only. After a restart it does not look it up again, and the next round pays the accounts that are left as usual, even while that transaction still waits to be mined. So while the log says that it waits, restart payouts only once you know where it is (mined, or dropped and repeated by hand).
