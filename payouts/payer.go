package payouts

import (
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/storage"
	"github.com/virbicoin/vbc-pool/util"
)

const txCheckInterval = 5 * time.Second

// How long a payout waits for its tx to be mined when the config has no receiptTimeout.
// A tx is normally mined within a block or two, so this only ends a wait that would not end by itself.
const defaultReceiptTimeout = 30 * time.Minute

// cancelDepth is how many blocks deep in the chain it has to be that a payout moved no coins, before
// its amount is credited back: its transaction, mined and failed, or with RESOLVE_PAYOUT=1 another
// transaction of the pool account with its nonce. Short of the chain being rewritten that deep, the
// payout's transaction can then no longer pay the miner. A node that prunes old states still has the
// one of 30 blocks ago (Gvbc keeps 128, Ovbc 64).
const cancelDepth = 30

type PayoutsConfig struct {
	Enabled      bool   `json:"enabled"`
	RequirePeers int64  `json:"requirePeers"`
	Interval     string `json:"interval"`
	Daemon       string `json:"daemon"`
	Timeout      string `json:"timeout"`
	Address      string `json:"address"`
	Gas          string `json:"gas"`
	GasPrice     string `json:"gasPrice"`
	AutoGas      bool   `json:"autoGas"`
	// In Shannon
	Threshold int64 `json:"threshold"`
	BgSave    bool  `json:"bgsave"`
	// How long to wait for a payout tx to be mined, e.g. "30m". Optional: defaultReceiptTimeout when left out.
	ReceiptTimeout string `json:"receiptTimeout"`
}

// receiptTimeout is the configured wait for a payout tx to be mined. A config written before the
// option existed has no value, and a wait of zero or less would give up on every payout, so both
// get the default.
func (self PayoutsConfig) receiptTimeout() time.Duration {
	if len(self.ReceiptTimeout) == 0 {
		return defaultReceiptTimeout
	}
	timeout := util.MustParseDuration(self.ReceiptTimeout)
	if timeout <= 0 {
		log.Printf("Ignoring payouts receiptTimeout %q, using %v", self.ReceiptTimeout, defaultReceiptTimeout)
		return defaultReceiptTimeout
	}
	return timeout
}

type PayoutsProcessor struct {
	config   *PayoutsConfig
	backend  *storage.RedisClient
	rpc      *rpc.RPCClient
	halt     bool
	lastFail error

	// The payees whose payout failed in the chain since the module was started, and its tx. Every
	// try costs the pool the gas, so they are not paid again until the module is restarted.
	failed map[string]string

	// How often, and for how long, a payout tx is looked up until it is mined
	receiptCheckInterval time.Duration
	receiptTimeout       time.Duration
}

func NewPayoutsProcessor(cfg *PayoutsConfig, backend *storage.RedisClient) *PayoutsProcessor {
	u := &PayoutsProcessor{config: cfg, backend: backend, failed: map[string]string{}}
	u.rpc = rpc.NewRPCClient("PayoutsProcessor", cfg.Daemon, cfg.Timeout)
	u.receiptCheckInterval = txCheckInterval
	u.receiptTimeout = cfg.receiptTimeout()
	return u
}

func (u *PayoutsProcessor) Start() {
	log.Println("Starting payouts")

	if u.mustResolvePayout() {
		log.Println("Running with env RESOLVE_PAYOUT=1, now trying to resolve locked payouts")
		u.resolvePayouts()
		log.Println("Now you have to restart payouts module with RESOLVE_PAYOUT=0 for normal run")
		return
	}

	intv := util.MustParseDuration(u.config.Interval)
	timer := time.NewTimer(intv)
	log.Printf("Set payouts interval to %v", intv)
	log.Printf("Set payout tx confirmation timeout to %v", u.receiptTimeout)

	if !u.mayStart() {
		return
	}

	// Immediately process payouts after start
	u.process()
	timer.Reset(intv)

	go func() {
		for {
			select {
			case <-timer.C:
				u.process()
				timer.Reset(intv)
			}
		}
	}()
}

// mayStart tells whether payouts can run: with nothing under way, and with a payout under way that
// this version recorded, which the first round takes to its end. A debit or a lock without such a
// record was left by an older version or by hand, and only the operator can tell whether its payment
// was made (docs/PAYOUTS.md).
func (u *PayoutsProcessor) mayStart() bool {
	payout, err := u.backend.GetPayout()
	if err != nil {
		log.Println("Unable to start payouts:", err)
		return false
	}
	payments, err := u.backend.GetPendingPayments()
	if err != nil {
		log.Println("Unable to start payouts, failed to read the pending payments:", err)
		return false
	}
	if payout != nil {
		if len(payments) != 1 || payments[0].Address != payout.Login || payments[0].Amount != payout.Amount {
			log.Printf("Unable to start payouts: the payout under way (%v Shannon to %s, tx %s) is not the one pending payment. "+
				"You have to resolve it. Pending payments:\n %v", payout.Amount, payout.Login, payout.TxHash, formatPendingPayments(payments))
			return false
		}
		log.Printf("A payout is under way: %v Shannon to %s, tx %s. The first round takes it to its end", payout.Amount, payout.Login, payout.TxHash)
		return true
	}
	if len(payments) > 0 {
		log.Printf("Previous payout failed, you have to resolve it. List of failed payments:\n %v",
			formatPendingPayments(payments))
		return false
	}
	locked, err := u.backend.IsPayoutsLocked()
	if err != nil {
		log.Println("Unable to start payouts:", err)
		return false
	}
	if locked {
		log.Println("Unable to start payouts because they are locked")
		return false
	}
	return true
}

func (u *PayoutsProcessor) process() {
	if u.halt {
		log.Println("Payments suspended due to last critical error:", u.lastFail)
		return
	}
	if !u.settlePayout() {
		return
	}
	mustPay := 0
	minersPaid := 0
	totalAmount := big.NewInt(0)
	payees, err := u.backend.GetPayees()
	if err != nil {
		log.Println("Error while retrieving payees from backend:", err)
		return
	}

	for _, login := range payees {
		amount, err := u.backend.GetBalance(login)
		if err != nil {
			log.Printf("Error while retrieving balance for %s: %v", login, err)
			continue
		}
		amountInShannon := big.NewInt(amount)

		// Shannon^2 = Wei
		amountInWei := new(big.Int).Mul(amountInShannon, util.Shannon)

		if !u.reachedThreshold(amountInShannon) {
			continue
		}
		mustPay++

		// The login is a key read back from the backend. Check it before anything is locked or
		// debited, so that a payee that cannot be paid leaves nothing to resolve and the others
		// are still paid.
		if err := validatePayee(login); err != nil {
			log.Printf("Skipping payout of %v Shannon to %q: %v. Its balance is left untouched in the backend", amount, login, err)
			continue
		}
		if txHash, ok := u.failed[login]; ok {
			log.Printf("Skipping payout of %v Shannon to %s: its payout tx %s failed. Its balance is left untouched in the backend. "+
				"Restart payouts to try it again", amount, login, txHash)
			continue
		}

		// Require active peers before processing
		if !u.checkPeers() {
			break
		}
		// Require unlocked account
		if !u.isUnlockedAccount() {
			break
		}

		// Check if we have enough funds
		poolBalance, err := u.rpc.GetBalance(u.config.Address)
		if err != nil {
			// Nothing is locked or debited yet, so this ends the round like the two checks above and
			// the next round reads the balance again. It used to halt payouts: a node that was
			// restarting or briefly unreachable stopped every later payout until the process was
			// restarted.
			log.Println("Unable to process payouts, failed to retrieve the pool balance from node:", err)
			break
		}
		if poolBalance.Cmp(amountInWei) < 0 {
			err := fmt.Errorf("Not enough balance for payment, need %s Wei, pool has %s Wei",
				amountInWei.String(), poolBalance.String())
			u.halt = true
			u.lastFail = err
			break
		}

		gas, gasPrice, err := u.payoutGas(login, amountInWei)
		if err != nil {
			// Nothing is locked or debited: the payee keeps its balance, and the others are paid
			log.Printf("Skipping payout of %v Shannon to %s: failed to get the gas for it from the node: %v", amount, login, err)
			continue
		}

		// The pool account pays the gas on top of the amount, and the miners' balances do not count
		// it, so an account can be short of it with nothing wrong. Nothing is locked or debited yet:
		// the round ends, and the next one looks again. Such a payout used to be locked, debited and
		// refused by the node in every round, until the account held enough. (The amount is checked
		// before, on its own: for a transfer the account cannot cover, a node estimates no gas.)
		needed := new(big.Int).Add(amountInWei, new(big.Int).Mul(gas, gasPrice))
		if poolBalance.Cmp(needed) < 0 {
			log.Printf("Unable to process payouts, the payment of %v Shannon to %s needs %s Wei with its gas, pool has %s Wei",
				amount, login, needed, poolBalance)
			break
		}

		// The transfer is signed before anything is written. What is locked and debited next is
		// tied to this one transaction, whatever happens to the payer afterwards.
		payout, err := u.signPayout(login, amount, amountInWei, gas, gasPrice)
		if err != nil {
			log.Printf("Unable to process payouts, failed to sign the payment of %v Shannon to %s: %v", amount, login, err)
			break
		}

		// Lock payments, debit the miner's balance and keep the signed transaction, all or nothing
		err = u.backend.BeginPayout(payout)
		if errors.Is(err, storage.ErrBalanceTooSmall) {
			log.Printf("Skipping payout of %v Shannon to %s: its balance is smaller by now. Is a second payouts process running?", amount, login)
			continue
		}
		if err != nil {
			// Nothing was sent. When only the answer was lost, the payout is recorded and the next
			// round goes on from the record.
			log.Printf("Failed to lock payment for %s, %v Shannon: %v", login, amount, err)
			break
		}
		log.Printf("Locked payment for %s, %v Shannon, tx %s with nonce %d", login, amount, payout.TxHash, payout.Nonce)

		// Send it, wait for it to be mined and write it as paid, before further payouts
		done, paid := u.followPayout(payout)
		if !done {
			break
		}
		if paid {
			minersPaid++
			totalAmount.Add(totalAmount, big.NewInt(amount))
		}
	}

	if mustPay > 0 {
		log.Printf("Paid total %v Shannon to %v of %v payees", totalAmount, minersPaid, mustPay)
	} else {
		log.Println("No payees that have reached payout threshold")
	}

	// Save redis state to disk
	if minersPaid > 0 && u.config.BgSave {
		u.bgSave()
	}
}

// validatePayee tells why coins must not be sent to login, or returns nil.
func validatePayee(login string) error {
	if util.IsZeroHash(login) {
		return errors.New("it is the zero address")
	}
	if !util.IsValidHexAddress(login) {
		return errors.New("it is not a 20-byte hex address")
	}
	return nil
}

// payoutGas gives the gas and the gas price (in Wei) of a payout's transfer: the ones of the config,
// or with autoGas the node's estimate for this transfer and its current price.
func (u *PayoutsProcessor) payoutGas(login string, amountInWei *big.Int) (gas, gasPrice *big.Int, err error) {
	if !u.config.AutoGas {
		return util.String2Big(u.config.Gas), util.String2Big(u.config.GasPrice), nil
	}
	estimate, err := u.rpc.EstimateGas(u.config.Address, login, hexutil.EncodeBig(amountInWei))
	if err != nil {
		return nil, nil, err
	}
	gasPrice, err = u.rpc.GasPrice()
	if err != nil {
		return nil, nil, err
	}
	return new(big.Int).SetUint64(estimate), gasPrice, nil
}

// signPayout has the node sign a payout's transfer with the next nonce of the pool account, and
// checks the signed transaction against what was asked for: the payee's balance is debited for this
// transaction and no other.
func (u *PayoutsProcessor) signPayout(login string, amount int64, amountInWei, gas, gasPrice *big.Int) (*storage.Payout, error) {
	nonce, err := u.rpc.GetTransactionCount(u.config.Address, "pending")
	if err != nil {
		return nil, fmt.Errorf("the nonce of the pool account: %v", err)
	}
	raw, err := u.rpc.SignTransaction(u.config.Address, login, hexutil.EncodeBig(gas), hexutil.EncodeBig(gasPrice),
		hexutil.EncodeBig(amountInWei), hexutil.EncodeUint64(nonce))
	if err != nil {
		return nil, err
	}
	txHash, err := checkSignedTransfer(raw, u.config.Address, login, amountInWei, gas, gasPrice, nonce)
	if err != nil {
		return nil, fmt.Errorf("the node did not sign the transfer it was asked for: %v", err)
	}
	return &storage.Payout{Login: login, Amount: amount, Nonce: nonce, TxHash: txHash, Raw: raw}, nil
}

// checkSignedTransfer reads a signed transaction and gives its hash, when it is the plain transfer
// of value from from to to with this gas, gas price and nonce.
func checkSignedTransfer(raw, from, to string, value, gas, gasPrice *big.Int, nonce uint64) (string, error) {
	data, err := hexutil.Decode(raw)
	if err != nil {
		return "", err
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(data); err != nil {
		return "", err
	}
	var signer types.Signer = types.HomesteadSigner{}
	if tx.Protected() {
		signer = types.LatestSignerForChainID(tx.ChainId())
	}
	sender, err := types.Sender(signer, tx)
	switch {
	case err != nil:
		return "", err
	case !strings.EqualFold(sender.Hex(), from):
		return "", fmt.Errorf("it is signed by %s, not by %s", sender.Hex(), from)
	case tx.To() == nil || !strings.EqualFold(tx.To().Hex(), to):
		return "", fmt.Errorf("it goes to %v, not to %s", tx.To(), to)
	case tx.Value().Cmp(value) != 0:
		return "", fmt.Errorf("it sends %v Wei, not %v", tx.Value(), value)
	case new(big.Int).SetUint64(tx.Gas()).Cmp(gas) != 0 || tx.GasPrice().Cmp(gasPrice) != 0:
		return "", fmt.Errorf("it pays for %d gas at %v Wei, not for %v at %v", tx.Gas(), tx.GasPrice(), gas, gasPrice)
	case tx.Nonce() != nonce:
		return "", fmt.Errorf("it has nonce %d, not %d", tx.Nonce(), nonce)
	case len(tx.Data()) != 0:
		return "", errors.New("it carries data")
	}
	return tx.Hash().Hex(), nil
}

// settlePayout takes the payout that an earlier round, or an earlier run of the payer, left under
// way to its end, and tells whether this round may begin new ones: when there is none, or when it
// is done now. A payer that is started after one that stopped in the middle goes on here.
func (u *PayoutsProcessor) settlePayout() bool {
	p, err := u.backend.GetPayout()
	if err != nil {
		log.Println("No payouts in this round, failed to read the payout under way:", err)
		return false
	}
	if p == nil {
		return true
	}
	log.Printf("A payout is under way: %v Shannon to %s, tx %s with nonce %d", p.Amount, p.Login, p.TxHash, p.Nonce)
	done, _ := u.followPayout(p)
	return done
}

// followPayout takes a payout that is recorded in the backend to its end, from wherever it is: it
// hands the signed transaction to the node unless the node has it, waits for it to be mined and
// writes the payment as paid, or credits it back when the transaction failed (returnPayout). It tells
// whether the payout is done, and whether the miner was paid. When it is not done, the record stays
// and the next round follows it again, with the same signed transaction: sent once more, it is still
// the one transfer.
func (u *PayoutsProcessor) followPayout(p *storage.Payout) (done, paid bool) {
	receipt, known, err := u.lookUp(p.TxHash)
	if err != nil {
		log.Printf("No further payouts in this round: failed to look up payout tx %s for %s: %v", p.TxHash, p.Login, err)
		return false, false
	}
	if receipt == nil {
		waitUntil := time.Unix(p.Sent, 0).Add(u.receiptTimeout)
		switch {
		case !known:
			// It never reached the node, or the node dropped it
			if !u.sendPayout(p) {
				return false, false
			}
			waitUntil = time.Now().Add(u.receiptTimeout)
		case p.Sent == 0:
			// The node has it, and the payer stopped before it could note that
			u.markSent(p)
			waitUntil = time.Now().Add(u.receiptTimeout)
		}
		if receipt = u.waitForReceipt(p.TxHash, waitUntil); receipt == nil {
			// The next tx is not stacked on one that may never be mined: the round ends here, and
			// the next rounds look this tx up first.
			log.Printf("Payout tx %s for %s, %v Shannon, is not mined %v after it was sent. It stays pending: "+
				"check the tx in a block explorer and see \"Transaction Didn't Confirm\" in docs/PAYOUTS.md. "+
				"No further payouts until it is mined", p.TxHash, p.Login, p.Amount, u.receiptTimeout)
			return false, false
		}
	}
	if receipt.Failed() {
		return u.returnPayout(p), false
	}

	written, err := u.backend.FinishPayout(p)
	if err != nil {
		log.Printf("Failed to log payment data for %s, %v Shannon, tx: %s: %v. The next round writes it", p.Login, p.Amount, p.TxHash, err)
		return false, false
	}
	if !written {
		log.Printf("The payment of %v Shannon to %s, tx %s, was written before", p.Amount, p.Login, p.TxHash)
		return true, true
	}
	log.Printf("Payout tx successful for %s: %s", p.Login, p.TxHash)
	log.Printf("Paid %v Shannon to %v, TxHash: %v", p.Amount, p.Login, p.TxHash)
	return true, true
}

// returnPayout credits a payout back whose transaction is mined and failed, and tells whether the
// payout is done. A failed transaction moves no coins: the payee is a contract that refuses them, or
// that needs more gas than the transaction carried. It used to be written as paid like any other.
//
// While the transaction is not cancelDepth blocks deep, the chain can be rewritten and the same
// transaction be mined again and pay, so the payout stays under way and a later round looks again.
// A node without peers is not asked: its chain may not be the one of the network.
func (u *PayoutsProcessor) returnPayout(p *storage.Payout) bool {
	log.Printf("Payout tx failed for %s: %s. Address contract throws on incoming tx or needs more gas", p.Login, p.TxHash)
	if !u.checkPeers() {
		return false
	}
	deep, err := u.failedDeep(p.TxHash)
	if err != nil {
		log.Printf("No further payouts in this round: failed to look up how deep the failed tx is in the chain: %v", err)
		return false
	}
	if !deep {
		log.Printf("No further payouts in this round: the %v Shannon go back to %s when the failed tx is %d blocks deep in the chain", p.Amount, p.Login, cancelDepth)
		return false
	}
	u.failed[p.Login] = p.TxHash
	credited, err := u.backend.CancelPayout(p)
	if err != nil {
		log.Printf("Failed to credit %v Shannon back to %s: %v. The next round does it", p.Amount, p.Login, err)
		return false
	}
	if credited {
		log.Printf("Credited %v Shannon back to %s. It is not paid again until payouts are restarted", p.Amount, p.Login)
	} else {
		log.Printf("The %v Shannon were credited back to %s before", p.Amount, p.Login)
	}
	return true
}

// failedDeep tells whether a transaction that failed is cancelDepth blocks deep in the chain, or more.
// It reads the head first and the receipt after it. The other way round, the chain could be rewritten
// between the two and the transaction be mined again and pay: its old receipt would look deep under
// the new head.
func (u *PayoutsProcessor) failedDeep(txHash string) (bool, error) {
	head, err := u.rpc.GetBlockNumber()
	if err != nil {
		return false, err
	}
	receipt, err := u.rpc.GetTxReceipt(txHash)
	if err != nil {
		return false, err
	}
	if receipt == nil || !receipt.Confirmed() || !receipt.Failed() {
		return false, errors.New("the chain was rewritten, and it is not mined and failed any more")
	}
	if !strings.EqualFold(receipt.TxHash, txHash) {
		return false, fmt.Errorf("the node gave the receipt of another tx: %q", receipt.TxHash)
	}
	number, err := hexutil.DecodeUint64(receipt.BlockNumber)
	if err != nil {
		return false, fmt.Errorf("the block number %q of its receipt: %v", receipt.BlockNumber, err)
	}
	return head >= number && head-number >= cancelDepth, nil
}

// lookUp asks the node about a payout tx: its receipt when it is mined, else whether the node holds
// the tx.
func (u *PayoutsProcessor) lookUp(txHash string) (*rpc.TxReceipt, bool, error) {
	receipt, err := u.rpc.GetTxReceipt(txHash)
	if err != nil {
		return nil, false, err
	}
	if receipt != nil && receipt.Confirmed() {
		return receipt, true, nil
	}
	tx, err := u.rpc.GetTxByHash(txHash)
	if err != nil {
		return nil, false, err
	}
	return nil, tx != nil, nil
}

// sendPayout hands the payout's signed transaction to the node, and tells whether the node has it
// now: also when it had it before.
func (u *PayoutsProcessor) sendPayout(p *storage.Payout) bool {
	if _, err := u.rpc.SendRawTransaction(p.Raw); err != nil && !alreadyKnown(err) {
		log.Printf("Failed to send payment to %s, %v Shannon, tx %s with nonce %d: %v. It stays locked, and the next round sends "+
			"it again. See \"Transaction Cannot Be Sent\" in docs/PAYOUTS.md if the error stays", p.Login, p.Amount, p.TxHash, p.Nonce, err)
		return false
	}
	log.Printf("Sent %v Shannon to %v, TxHash: %v", p.Amount, p.Login, p.TxHash)
	u.markSent(p)
	return true
}

// alreadyKnown tells whether a node refused a transaction because it has that very transaction:
// Gvbc says "already known" while the tx waits in it, Ovbc "Transaction with the same hash was
// already imported." while it waits and also once it is mined.
func alreadyKnown(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "already known") || strings.Contains(message, "already imported")
}

// markSent notes in the record when the node took the tx. The payout goes on without the note.
func (u *PayoutsProcessor) markSent(p *storage.Payout) {
	if err := u.backend.MarkPayoutSent(p); err != nil {
		log.Printf("Failed to note that payout tx %s was sent: %v", p.TxHash, err)
	}
}

// waitForReceipt looks a payout tx up until it is mined, and gives its receipt. It gives up at
// until, with nil: a tx that the network dropped is never mined, and waiting for it without a limit
// kept every later payout waiting until the process was restarted.
func (u *PayoutsProcessor) waitForReceipt(txHash string, until time.Time) *rpc.TxReceipt {
	for time.Now().Before(until) {
		log.Printf("Waiting for tx confirmation: %v", txHash)
		time.Sleep(u.receiptCheckInterval)
		receipt, err := u.rpc.GetTxReceipt(txHash)
		if err != nil {
			log.Printf("Failed to get tx receipt for %v: %v", txHash, err)
		} else if receipt != nil && receipt.Confirmed() {
			return receipt
		}
	}
	return nil
}

func (self PayoutsProcessor) isUnlockedAccount() bool {
	_, err := self.rpc.Sign(self.config.Address, "0x0")
	if err != nil {
		log.Println("Unable to process payouts:", err)
		return false
	}
	return true
}

func (self PayoutsProcessor) checkPeers() bool {
	n, err := self.rpc.GetPeerCount()
	if err != nil {
		log.Println("Unable to start payouts, failed to retrieve number of peers from node:", err)
		return false
	}
	if n < self.config.RequirePeers {
		log.Println("Unable to start payouts, number of peers on a node is less than required", self.config.RequirePeers)
		return false
	}
	return true
}

func (self PayoutsProcessor) reachedThreshold(amount *big.Int) bool {
	return big.NewInt(self.config.Threshold).Cmp(amount) < 0
}

func formatPendingPayments(list []*storage.PendingPayment) string {
	var s string
	for _, v := range list {
		s += fmt.Sprintf("\tAddress: %s, Amount: %v Shannon, %v\n", v.Address, v.Amount, time.Unix(v.Timestamp, 0))
	}
	return s
}

func (self PayoutsProcessor) bgSave() {
	result, err := self.backend.BgSave()
	if err != nil {
		log.Println("Failed to perform BGSAVE on backend:", err)
		return
	}
	log.Println("Saving backend state to disk:", result)
}

// resolvePayouts is the maintenance run (RESOLVE_PAYOUT=1). A payout under way is settled by what
// the chain says (resolvePayout). Pending payments without a record were left by an older version,
// which kept nothing of their transaction: they are credited back, which is only right when the
// operator has checked that no payment was made (docs/PAYOUTS.md).
func (u *PayoutsProcessor) resolvePayouts() {
	payout, err := u.backend.GetPayout()
	if err != nil {
		log.Println("Unable to resolve payouts:", err)
		return
	}
	if payout != nil {
		if u.resolvePayout(payout) && u.config.BgSave {
			u.bgSave()
		}
		return
	}

	payments, err := u.backend.GetPendingPayments()
	if err != nil {
		log.Println("Unable to resolve payouts, failed to read the pending payments:", err)
		return
	}
	if len(payments) > 0 {
		log.Printf("Will credit back following balances:\n%s", formatPendingPayments(payments))

		for _, v := range payments {
			err := u.backend.RollbackBalance(v.Address, v.Amount)
			if err != nil {
				log.Printf("Failed to credit %v Shannon back to %s, error is: %v", v.Amount, v.Address, err)
				return
			}
			log.Printf("Credited %v Shannon back to %s", v.Amount, v.Address)
		}
	} else {
		log.Println("No pending payments to resolve")
	}
	// Also with nothing pending: a lock alone keeps payouts from starting. It used to be left, under
	// the message that payouts were unlocked.
	if err := u.backend.UnlockPayouts(); err != nil {
		log.Println("Failed to unlock payouts:", err)
		return
	}

	if u.config.BgSave {
		u.bgSave()
	}
	log.Println("Payouts unlocked")
}

// resolvePayout settles the payout under way by its transaction in the chain, and tells whether it
// changed anything. Mined: it is written as paid, or credited back when it failed, as in a normal
// run (returnPayout). Held by the node, or unknown to it with its nonce still free: it can still be
// mined, so nothing changes and a normal run goes on with it. Only when another transaction of the
// pool account has taken the nonce, cancelDepth blocks deep, can this one never be mined: the amount
// goes back to the miner's balance and payouts are unlocked. It used to credit back whatever was
// pending without a look at the chain, also a payment that had been made.
func (u *PayoutsProcessor) resolvePayout(p *storage.Payout) bool {
	what := fmt.Sprintf("payout of %v Shannon to %s, tx %s with nonce %d", p.Amount, p.Login, p.TxHash, p.Nonce)
	receipt, known, err := u.lookUp(p.TxHash)
	switch {
	case err != nil:
		log.Printf("Unable to resolve the %s: failed to look up its tx: %v", what, err)
		return false
	case receipt != nil && receipt.Failed():
		return u.returnPayout(p)
	case receipt != nil:
		done, err := u.backend.FinishPayout(p)
		if err != nil || !done {
			log.Printf("The %s is mined. Failed to write it as paid (written: %v): %v", what, done, err)
			return false
		}
		log.Printf("The %s is mined: written as paid. Payouts unlocked", what)
		return true
	case known:
		log.Printf("The %s waits in the node to be mined: nothing to resolve. A normal run waits for it", what)
		return false
	}
	taken, err := u.nonceTaken(p.Nonce)
	if err != nil {
		log.Printf("Unable to resolve the %s: failed to read the transactions of the pool account: %v", what, err)
		return false
	}
	if !taken {
		log.Printf("The %s is not mined and the node does not hold its tx, but no other transaction of the pool account is in the chain "+
			"with its nonce, %d blocks deep: the tx can still be mined, so nothing is credited back. A normal run sends it again", what, cancelDepth)
		return false
	}
	done, err := u.backend.CancelPayout(p)
	if err != nil || !done {
		log.Printf("Failed to credit back the %s (credited: %v): %v", what, done, err)
		return false
	}
	log.Printf("Another transaction of the pool account has the nonce, so the %s can no longer be mined. "+
		"Credited %v Shannon back to %s. Payouts unlocked", what, p.Amount, p.Login)
	return true
}

// nonceTaken tells whether the chain has a transaction of the pool account with this nonce,
// cancelDepth blocks deep or more.
func (u *PayoutsProcessor) nonceTaken(nonce uint64) (bool, error) {
	head, err := u.rpc.GetBlockNumber()
	if err != nil {
		return false, err
	}
	if head < cancelDepth {
		return false, nil
	}
	count, err := u.rpc.GetTransactionCount(u.config.Address, hexutil.EncodeUint64(head-cancelDepth))
	if err != nil {
		return false, err
	}
	return count > nonce, nil
}

func (self PayoutsProcessor) mustResolvePayout() bool {
	v, _ := strconv.ParseBool(os.Getenv("RESOLVE_PAYOUT"))
	return v
}
