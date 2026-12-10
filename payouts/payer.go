package payouts

import (
	"errors"
	"fmt"
	"log"
	"math/big"
	"os"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/storage"
	"github.com/virbicoin/vbc-pool/util"
)

const txCheckInterval = 5 * time.Second

// How long a payout waits for its tx to be mined when the config has no receiptTimeout.
// A tx is normally mined within a block or two, so this only ends a wait that would not end by itself.
const defaultReceiptTimeout = 30 * time.Minute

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

func (self PayoutsConfig) GasHex() string {
	x := util.String2Big(self.Gas)
	return hexutil.EncodeBig(x)
}

func (self PayoutsConfig) GasPriceHex() string {
	x := util.String2Big(self.GasPrice)
	return hexutil.EncodeBig(x)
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

	// How often, and for how long, a payout tx is looked up until it is mined
	receiptCheckInterval time.Duration
	receiptTimeout       time.Duration

	// The payout tx that was not mined within receiptTimeout, until it is seen mined
	unconfirmed *unconfirmedPayout
}

// unconfirmedPayout is a payout tx that was sent, written as paid, and not mined in time. While the
// node holds it unmined, no further payout is sent: a tx sent after it takes the next nonce and waits
// behind it, and every round would debit and write one more payment that is not made.
type unconfirmedPayout struct {
	txHash string
	login  string
	amount int64
}

func NewPayoutsProcessor(cfg *PayoutsConfig, backend *storage.RedisClient) *PayoutsProcessor {
	u := &PayoutsProcessor{config: cfg, backend: backend}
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

	payments := u.backend.GetPendingPayments()
	if len(payments) > 0 {
		log.Printf("Previous payout failed, you have to resolve it. List of failed payments:\n %v",
			formatPendingPayments(payments))
		return
	}

	locked, err := u.backend.IsPayoutsLocked()
	if err != nil {
		log.Println("Unable to start payouts:", err)
		return
	}
	if locked {
		log.Println("Unable to start payouts because they are locked")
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

func (u *PayoutsProcessor) process() {
	if u.halt {
		log.Println("Payments suspended due to last critical error:", u.lastFail)
		return
	}
	if !u.settleUnconfirmed() {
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

		// Lock payments for current payout
		err = u.backend.LockPayouts(login, amount)
		if err != nil {
			log.Printf("Failed to lock payment for %s: %v", login, err)
			u.halt = true
			u.lastFail = err
			break
		}
		log.Printf("Locked payment for %s, %v Shannon", login, amount)

		// Debit miner's balance and update stats
		err = u.backend.UpdateBalance(login, amount)
		if err != nil {
			log.Printf("Failed to update balance for %s, %v Shannon: %v", login, amount, err)
			u.halt = true
			u.lastFail = err
			break
		}

		value := hexutil.EncodeBig(amountInWei)
		txHash, err := u.rpc.SendTransaction(u.config.Address, login, u.config.GasHex(), u.config.GasPriceHex(), value, u.config.AutoGas)
		if err != nil {
			log.Printf("Failed to send payment to %s, %v Shannon: %v. Check outgoing tx for %s in block explorer and docs/PAYOUTS.md",
				login, amount, err, login)
			u.halt = true
			u.lastFail = err
			break
		}

		// Log transaction hash
		err = u.backend.WritePayment(login, txHash, amount)
		if err != nil {
			log.Printf("Failed to log payment data for %s, %v Shannon, tx: %s: %v", login, amount, txHash, err)
			u.halt = true
			u.lastFail = err
			break
		}

		minersPaid++
		totalAmount.Add(totalAmount, big.NewInt(amount))
		log.Printf("Paid %v Shannon to %v, TxHash: %v", amount, login, txHash)

		// Wait for TX confirmation before further payouts
		if !u.waitForReceipt(login, txHash) {
			// The payment is already written and the lock released, so there is nothing to resolve
			// in the backend. The next tx is not stacked on one that may never be mined: the round
			// ends here, and the next rounds look the tx up first and pay the remaining payees once
			// it is mined.
			u.unconfirmed = &unconfirmedPayout{txHash: txHash, login: login, amount: amount}
			log.Printf("Payout tx %s for %s, %v Shannon, was not confirmed within %v. It is recorded as paid: "+
				"check the tx in a block explorer and see \"Transaction Didn't Confirm\" in docs/PAYOUTS.md. "+
				"No further payouts until it is mined", txHash, login, amount, u.receiptTimeout)
			break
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

// waitForReceipt looks the payout tx up until it is mined, and reports whether it was.
// It gives up after receiptTimeout: a tx that the network dropped is never mined, and waiting
// for it without a limit kept every later payout waiting until the process was restarted.
func (u *PayoutsProcessor) waitForReceipt(login, txHash string) bool {
	deadline := time.Now().Add(u.receiptTimeout)
	for {
		log.Printf("Waiting for tx confirmation: %v", txHash)
		time.Sleep(u.receiptCheckInterval)
		receipt, err := u.rpc.GetTxReceipt(txHash)
		if err != nil {
			log.Printf("Failed to get tx receipt for %v: %v", txHash, err)
		} else if receipt != nil && receipt.Confirmed() {
			// Tx has been mined
			if receipt.Successful() {
				log.Printf("Payout tx successful for %s: %s", login, txHash)
			} else {
				log.Printf("Payout tx failed for %s: %s. Address contract throws on incoming tx.", login, txHash)
			}
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
	}
}

// settleUnconfirmed looks up the payout tx that an earlier round left unmined, and tells whether this
// round may send payouts: when there is none, or it has been mined since. While the node still holds
// it, the round sends nothing. When the node does not know it any more (it was dropped), its payee
// was debited but not paid, and payouts halt for the operator (docs/PAYOUTS.md): a new tx would take
// its nonce, and could itself be undone if the dropped one is still mined somewhere. When the node
// cannot be asked, the round sends nothing and the next one asks again.
func (u *PayoutsProcessor) settleUnconfirmed() bool {
	tx := u.unconfirmed
	if tx == nil {
		return true
	}
	receipt, err := u.rpc.GetTxReceipt(tx.txHash)
	mined := err == nil && receipt != nil && receipt.Confirmed()
	var known *rpc.Tx
	if err == nil && !mined {
		known, err = u.rpc.GetTxByHash(tx.txHash)
	}
	switch {
	case err != nil:
		log.Printf("No payouts in this round: failed to look up payout tx %s for %s, which was not confirmed in time: %v", tx.txHash, tx.login, err)
		return false
	case mined:
		if !receipt.Successful() {
			log.Printf("Payout tx failed for %s: %s. Address contract throws on incoming tx.", tx.login, tx.txHash)
		}
	case known == nil:
		err := fmt.Errorf("payout tx %s for %s, %v Shannon, was not mined and the node does not know it any more: "+
			"the payee was debited but not paid", tx.txHash, tx.login, tx.amount)
		log.Printf("%v. Payouts are halted: see \"Transaction Didn't Confirm\" in docs/PAYOUTS.md, then restart payouts", err)
		u.halt = true
		u.lastFail = err
		return false
	case len(known.BlockHash) == 0:
		log.Printf("Payout tx %s for %s, %v Shannon, is still waiting to be mined: no payouts in this round, "+
			"so that no tx waits behind it (see \"Transaction Didn't Confirm\" in docs/PAYOUTS.md)", tx.txHash, tx.login, tx.amount)
		return false
	}
	// mined (when only the tx says so, its receipt is not there yet)
	log.Printf("Payout tx %s for %s, %v Shannon, which was not confirmed in time, is mined now: payouts go on", tx.txHash, tx.login, tx.amount)
	u.unconfirmed = nil
	return true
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

func (self PayoutsProcessor) resolvePayouts() {
	payments := self.backend.GetPendingPayments()

	if len(payments) > 0 {
		log.Printf("Will credit back following balances:\n%s", formatPendingPayments(payments))

		for _, v := range payments {
			err := self.backend.RollbackBalance(v.Address, v.Amount)
			if err != nil {
				log.Printf("Failed to credit %v Shannon back to %s, error is: %v", v.Amount, v.Address, err)
				return
			}
			log.Printf("Credited %v Shannon back to %s", v.Amount, v.Address)
		}
		err := self.backend.UnlockPayouts()
		if err != nil {
			log.Println("Failed to unlock payouts:", err)
			return
		}
	} else {
		log.Println("No pending payments to resolve")
	}

	if self.config.BgSave {
		self.bgSave()
	}
	log.Println("Payouts unlocked")
}

func (self PayoutsProcessor) mustResolvePayout() bool {
	v, _ := strconv.ParseBool(os.Getenv("RESOLVE_PAYOUT"))
	return v
}
