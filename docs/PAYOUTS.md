**First of all make sure your Redis instance and backups are configured properly http://redis.io/topics/persistence.**

> ⚠️ **Security Note**: Payout operations involve real cryptocurrency transfers. See [SECURITY.md](SECURITY.md) for security best practices including:
> - Set a strong Redis password (never leave empty)
> - Run payouts module on a separate, secured server
> - Never expose Redis to public networks
> - Validate addresses before sending transactions

Keep in mind that pool maintains all balances in **Shannon**.

Every Redis key below starts with the `coin` value of the config and a colon (`vbc:` with the example config).

# Processing and Resolving Payouts

**You MUST run payouts module in a separate process**, ideally don't run it as daemon and process payouts 2-3 times per day and watch how it goes. **You must configure logging**, otherwise it can lead to big problems. **Run one payouts process only**: a second one pays nobody twice, but the two get in each other's way and end their rounds early.

Module will fetch accounts and sequentially process payouts.

A round begins with the payout that an earlier round, or an earlier run of the module, left under way, and takes it to its end: see [The Payout Under Way](#the-payout-under-way). If that payout is not done, the round ends there.

Then, for every account who reached minimal threshold:

* Check that the account's login is an address (`0x` and 40 hex digits) and not the zero address

An account that fails this check is skipped and named in the log (`Skipping payout of ... Shannon to "..."`). Nothing is sent, locked or deducted for it, its balance stays in Redis, and the other accounts are still paid.

* Check if we have enough peers on a node
* Check that account is unlocked

If any of checks fails, the round ends.

* Check if we have enough money for payout (should not happen under normal circumstances)

If the node cannot tell the pool's balance (it is restarting or unreachable), the round ends there, as for the checks above: nothing is locked or deducted, and the next round (after `interval`) reads the balance again. If the balance is too low for the payment, payouts halt.

* Ask the node for the gas and the gas price of the transfer (with `autoGas`), and for the next nonce of the pool account
* Have the node sign the transfer (`eth_signTransaction`), and check what it signed: the pool account as sender, the miner as receiver, the amount, the nonce, no data

Nothing is written up to here. An account the node gives no gas for is skipped. If the node does not sign, or signs anything else than the transfer it was asked for, the round ends.

* In one step: lock payments, deduct balance of a miner, log pending payment and keep the signed transaction (`payments:sending`)

From here on the debit belongs to this one transaction: its hash, its nonce and its signed bytes are in Redis. Whatever happens to the module afterwards, the next round or the next run goes on with this transaction, and never signs a second one for the same debit.

* Hand the signed transaction to the node (`eth_sendRawTransaction`)
* Wait until the transaction is mined, for at most `receiptTimeout` (`30m` if the option is left out)
* In one step: write the payment with its TX hash, move the amount from the miner's pending to paid, drop the kept transaction and unlock payments

And so on. Repeat for every account.

A payment is written as paid when its transaction is mined, not when it is sent. Until then the amount is the miner's `pending`, and the account page shows it as "Payout in progress".

A transaction that is mined but failed (the payee is a contract that refuses coins) is written as paid like any other, as it always was. The log says `Payout tx failed for ...`.

After payout session, payment module will perform `BGSAVE` (background saving) on Redis if you have enabled `bgsave` option.

## The Payout Under Way

At most one payout is between its debit and its payment record. It is in one of three states:

| State | In Redis |
|---|---|
| Debited, transaction not sent | `payments:sending` without the field `sent`, the row `LOGIN:AMOUNT` in `payments:pending`, and `payments:lock` |
| Sent, not mined | the same, and `payments:sending` has the field `sent` |
| Mined | the row `TX:LOGIN:AMOUNT` in `payments:all` and `TX:AMOUNT` in `payments:LOGIN`. The three keys above are gone |

`HGETALL "vbc:payments:sending"` shows it: `login`, `amount` (Shannon), `nonce`, `tx` (the TX hash), `raw` (the signed transaction), `debited` and `sent` (unix times).

Every round, and so every start of the module, asks the node about that transaction first (`eth_getTransactionReceipt`, then `eth_getTransactionByHash`):

* **It is mined**: the payment is written, and the round goes on with the accounts that are left.
* **The node holds it, unmined**: the round waits for it until `receiptTimeout` after it was sent, then ends. See [Transaction Didn't Confirm](#transaction-didnt-confirm).
* **The node does not have it** (the module stopped before it was sent, the node refused it, or the node dropped it): the same signed transaction is handed to the node again. Handed over twice, it is still one transfer. If the node refuses it, the round ends: see [Transaction Cannot Be Sent](#transaction-cannot-be-sent).
* **The node cannot be asked** (it is restarting or unreachable): the round ends, and the next round asks again.

No account is paid while a payout is under way. The module credits nothing back by itself, and it never signs a second transaction for a payout under way. So it can stop or be restarted at any point: nobody is paid twice, and no payment is lost.

An error of Redis or of the node during a payment ends the round, and the next round (after `interval`) goes on from what is in Redis. Payouts halt only when the pool account holds too little for a payment.

## Transaction Didn't Confirm

When a payout's transaction is not mined within `receiptTimeout` (a duration such as `"30m"`, which is also the value used when the option is left out of the config), the log says:

```
Payout tx 0xe670...7331 for 0xb85150eb365e7df0941f0cf08235f987ba91506a, 166798415 Shannon, is not mined 30m0s after it was sent. It stays pending: check the tx in a block explorer and see "Transaction Didn't Confirm" in docs/PAYOUTS.md. No further payouts until it is mined
```

The round ends there, and the payout stays under way. Each following round looks the transaction up first, as described above, and pays nobody until it is mined: a transaction sent after it would take the next nonce and wait behind it. Once it is mined, the next round writes the payment and pays the accounts that are left. There is nothing to do.

If it waits for long, look at the node: its peers, and the transaction's gas price against what the network's miners take. The module does not replace a transaction. To give up on one that will not be mined:

1. Stop the payouts module.
2. Read the payout's nonce: `HGET "vbc:payments:sending" nonce`.
3. From the pool account, send a transfer of 0 coins to the pool account itself with that nonce and a higher gas price, so that it takes the place of the one that waits (`55` stands for the nonce):

```javascript
eth.sendTransaction({
  from: eth.coinbase,
  to: eth.coinbase,
  value: 0,
  nonce: 55,
  gasPrice: web3.toWei(100, 'shannon')
})
```

4. Wait until that transfer is 30 blocks deep in the chain.
5. Run the module with `RESOLVE_PAYOUT=1` (see below). It credits the amount back to the miner and unlocks payouts.
6. Start payouts again. The next round pays the miner with a new transaction.

**Do not send the payment itself by hand in step 3.** After step 5 the module would pay it a second time.

## Transaction Cannot Be Sent

When the node refuses a payout's transaction, the log says:

```
Failed to send payment to 0xb85150eb365e7df0941f0cf08235f987ba91506a, 166798415 Shannon, tx 0xe670...7331 with nonce 55: nonce too low. It stays locked, and the next round sends it again. See "Transaction Cannot Be Sent" in docs/PAYOUTS.md if the error stays
```

The round ends, the payout stays under way, and each round hands the same transaction to the node again. What the node says tells what to do:

* **`nonce too low`** (Gvbc), **`Transaction nonce is too low. Try incrementing the nonce.`** (Ovbc): another transaction of the pool account is in the chain with the payout's nonce, for example one of the faucet when it shares the pool account, or one sent by hand. The payout's transaction can never be mined. Wait until that other transaction is 30 blocks deep, then run the module with `RESOLVE_PAYOUT=1`: it credits the amount back and unlocks payouts, and the next round pays the miner with a new transaction. (Gvbc also says this once when the payout's own transaction was mined a moment before. The next round then finds it mined.)
* **`replacement transaction underpriced`** (Gvbc), **`... There is another transaction with same nonce in the queue ...`** (Ovbc): another transaction of the pool account with the payout's nonce waits in the node. Once it is mined, the node says `nonce too low`: go on as above.
* **`insufficient funds for gas * price + value`** (Gvbc), **`Insufficient funds. ...`** (Ovbc): the pool account holds less than the amount and the fee. Fund it, and the next round sends the transaction.
* **`transaction underpriced`** (Gvbc), **`... does not satisfy your node's minimal gas price ...`** (Ovbc): the node takes no transaction at the gas price this one was signed with. Lower the node's minimum, or give the transaction up as in [Transaction Didn't Confirm](#transaction-didnt-confirm), steps 1 to 6.
* **The node cannot be reached**: nothing to do. The next round sends it.

The nonce of a payout is what the node gives for the pool account's pending transactions (`eth_getTransactionCount` with `pending`). Gvbc counts the transactions of the account that wait in it. Ovbc counts only those in the block it is preparing, so with Ovbc as the payout node a transaction that the pool account sent by another way, and that still waits, can take the nonce of the next payout. That payout then ends up here.

## Resolving Failed Payments (automatic)

You run payouts in maintenance mode by setting up `RESOLVE_PAYOUT=1` or `RESOLVE_PAYOUT=True` environment variable:

```bash
RESOLVE_PAYOUT=1 ./vbc-pool payouts.json
```

Every maintenance run ends with the following message, and the process does nothing more:

```
Now you have to restart payouts module with RESOLVE_PAYOUT=0 for normal run
```

Stop it, then unset `RESOLVE_PAYOUT=1` or run payouts with `RESOLVE_PAYOUT=0`.

What the maintenance run does depends on what is in Redis.

### A Payout Under Way

With a payout under way (`payments:sending` exists), the run settles it by its transaction in the chain, as the payout node tells it:

* **Mined**: the payment is written as paid, and payouts are unlocked.

```
The payout of 166798415 Shannon to 0xb85150eb365e7df0941f0cf08235f987ba91506a, tx 0xe670...7331 with nonce 55 is mined: written as paid. Payouts unlocked
```

* **The node holds it, unmined**: nothing changes (`... waits in the node to be mined: nothing to resolve. A normal run waits for it`).
* **Not mined, the node does not have it, and no other transaction of the pool account is in the chain with its nonce, 30 blocks deep**: nothing changes, because the transaction can still be mined (`... the tx can still be mined, so nothing is credited back. A normal run sends it again`).
* **Another transaction of the pool account is in the chain with its nonce, 30 blocks deep or more**: the payout's transaction can never be mined. The amount is credited back to the miner, and payouts are unlocked.

```
Another transaction of the pool account has the nonce, so the payout of 166798415 Shannon to 0xb85150eb365e7df0941f0cf08235f987ba91506a, tx 0xe670...7331 with nonce 55 can no longer be mined. Credited 166798415 Shannon back to 0xb85150eb365e7df0941f0cf08235f987ba91506a. Payouts unlocked
```

So the run credits back only a payment that cannot be made any more. Older versions credited back whatever was pending without a look at the chain, and a payment that had been made was then paid a second time.

### Pending Payments an Older Version Left

Versions before `payments:sending` kept nothing of a payout's transaction. What they left in `payments:pending` (after `eth_sendTransaction` returned an error) has no payout under way, and the module does not start with it:

```
Previous payout failed, you have to resolve it. List of failed payments:
 Address: 0xb85150eb365e7df0941f0cf08235f987ba91506a, Amount: 166798415 Shannon, 2016-05-11 08:14:34
```

The maintenance run credits these back as it always did, and cannot tell whether a payment was made. **Look the pool account up in a block explorer first.** If the payment was made, do not run it, and follow [Resolving Failed Payment (manual)](#resolving-failed-payment-manual) instead. If it was not made, you will see:

```
Will credit back following balances:
Address: 0xb85150eb365e7df0941f0cf08235f987ba91506a, Amount: 166798415 Shannon, 2016-05-11 08:14:34
```

followed by

```
Credited 166798415 Shannon back to 0xb85150eb365e7df0941f0cf08235f987ba91506a
Payouts unlocked
```

If you see `No pending payments to resolve` we have no data about failed debits. A lock that was left alone (`payments:lock` with nothing pending) is removed in that case too.

## Resolving Failed Payment (manual)

You can perform manual maintenance using `gvbc` and `redis-cli` utilities. With a payout under way, prefer the maintenance run above: it changes all of the keys below in one step.

### Check For Failed Transactions:

Perform the following command in a `redis-cli`:

```
ZREVRANGE "vbc:payments:pending" 0 -1 WITHSCORES
```

Result will be like this:

> 1) "0xb85150eb365e7df0941f0cf08235f987ba91506a:25000000"

It's a pair of `LOGIN:AMOUNT`.

>2) "1462920526"

It's a `UNIXTIME`

`HGETALL "vbc:payments:sending"` gives the transaction of that payment when this version made it: look its `tx` up in a block explorer.

### Manual Payment Submission

**Make sure there is no TX sent using block explorer. Skip this step if payment actually exist in a blockchain.** With a payout under way, the module sends the kept transaction itself in its next round: do not send a payment by hand for it.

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
ZADD "vbc:payments:all" 1462920526 0xe670ec64341771606e55d6b4ca35a1a6b75ee3d5145a99d05921026d1527331:0xb85150eb365e7df0941f0cf08235f987ba91506a:25000000
```

```
ZADD "vbc:payments:0xb85150eb365e7df0941f0cf08235f987ba91506a" 1462920526 0xe670ec64341771606e55d6b4ca35a1a6b75ee3d5145a99d05921026d1527331:25000000
```

### Delete Erroneous Payment Entry

```
ZREM "vbc:payments:pending" "0xb85150eb365e7df0941f0cf08235f987ba91506a:25000000"
```

### Update Internal Stats

```
HINCRBY "vbc:finances" pending -25000000
HINCRBY "vbc:finances" paid 25000000
HINCRBY "vbc:miners:0xb85150eb365e7df0941f0cf08235f987ba91506a" pending -25000000
HINCRBY "vbc:miners:0xb85150eb365e7df0941f0cf08235f987ba91506a" paid 25000000
```

### Unlock Payouts

```
DEL "vbc:payments:lock"
DEL "vbc:payments:sending"
```

## Resolving Missing Payment Entries

If pool actually paid but didn't log transaction, scroll up to `Store Payment in Redis` section. You should have a transaction hash from block explorer.

## Upgrading From a Version Without `payments:sending`

* Stop the old payouts process between two rounds, with nothing pending: `ZCARD "vbc:payments:pending"` gives 0 and `EXISTS "vbc:payments:lock"` gives 0. Resolve what is pending with the old version first.
* The payout node has to offer `eth_signTransaction` and `eth_sendRawTransaction` for the unlocked pool account. Both are in the `eth` API of Gvbc and Ovbc. `eth_sendTransaction` is no longer used for payouts.
* Redis has to run Lua scripts (`EVAL`). Every Redis does, unless the command was renamed or an ACL denies it.
* To go back to the older version, stop payouts with no payout under way (`EXISTS "vbc:payments:sending"` gives 0). The older version does not know that key: it does not start with a payout under way, and its `RESOLVE_PAYOUT=1` credits a payout back whether it was paid or not.
