package rpc

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/virbicoin/vbc-pool/util"
)

type RPCClient struct {
	sync.RWMutex
	Url         string
	Name        string
	sick        bool
	sickRate    int
	successRate int
	client      *http.Client
}

type GetBlockReply struct {
	Number       string   `json:"number"`
	Hash         string   `json:"hash"`
	Nonce        string   `json:"nonce"`
	MixHash      string   `json:"mixHash"`
	Miner        string   `json:"miner"`
	Difficulty   string   `json:"difficulty"`
	GasLimit     string   `json:"gasLimit"`
	GasUsed      string   `json:"gasUsed"`
	Transactions []Tx     `json:"transactions"`
	Uncles       []string `json:"uncles"`
	// https://github.com/ethereum/EIPs/issues/95
	SealFields []string `json:"sealFields"`
}

type GetBlockReplyPart struct {
	Number     string `json:"number"`
	Difficulty string `json:"difficulty"`
}

const receiptStatusFailed = "0x0"

type TxReceipt struct {
	TxHash      string `json:"transactionHash"`
	GasUsed     string `json:"gasUsed"`
	BlockHash   string `json:"blockHash"`
	BlockNumber string `json:"blockNumber"`
	Status      string `json:"status"`
}

func (r *TxReceipt) Confirmed() bool {
	return len(r.BlockHash) > 0
}

// Failed tells whether the mined transaction failed, which moves no coins. Only a receipt that says so
// counts: one without a status, from before the chain had it, is not one of a failed transaction.
func (r *TxReceipt) Failed() bool {
	return r.Status == receiptStatusFailed
}

type Tx struct {
	Gas      string `json:"gas"`
	GasPrice string `json:"gasPrice"`
	Hash     string `json:"hash"`
	// BlockHash is empty while the tx waits to be mined (the node answers null)
	BlockHash string `json:"blockHash"`
}

type JSONRpcResp struct {
	Id     *json.RawMessage       `json:"id"`
	Result *json.RawMessage       `json:"result"`
	Error  map[string]interface{} `json:"error"`
}

func NewRPCClient(name, url, timeout string) *RPCClient {
	rpcClient := &RPCClient{Name: name, Url: url}
	timeoutIntv := util.MustParseDuration(timeout)
	rpcClient.client = &http.Client{
		Timeout: timeoutIntv,
	}
	return rpcClient
}

func (r *RPCClient) GetWork() ([]string, error) {
	rpcResp, err := r.doPost(r.Url, "eth_getWork", []string{})
	if err != nil {
		return nil, err
	}
	var reply []string
	err = json.Unmarshal(*rpcResp.Result, &reply)
	return reply, err
}

func (r *RPCClient) GetPendingBlock() (*GetBlockReplyPart, error) {
	rpcResp, err := r.doPost(r.Url, "eth_getBlockByNumber", []interface{}{"pending", false})
	if err != nil {
		return nil, err
	}
	if rpcResp.Result != nil {
		var reply *GetBlockReplyPart
		err = json.Unmarshal(*rpcResp.Result, &reply)
		return reply, err
	}
	return nil, nil
}

// GetBlockNumber returns the latest block height via eth_blockNumber.
// It is used as a height fallback for OpenEthereum-based clients (e.g. open-virbicoin),
// which return null for a pending block's number per the JSON-RPC spec.
func (r *RPCClient) GetBlockNumber() (uint64, error) {
	rpcResp, err := r.doPost(r.Url, "eth_blockNumber", []string{})
	if err != nil {
		return 0, err
	}
	var reply string
	err = json.Unmarshal(*rpcResp.Result, &reply)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.Replace(reply, "0x", "", -1), 16, 64)
}

// GetPendingBlockNumber returns the pending block height (number).
// For clients that return null for a pending block's number (e.g. open-virbicoin),
// it falls back to the latest block height + 1.
func (r *RPCClient) GetPendingBlockNumber() (int64, error) {
	reply, err := r.GetPendingBlock()
	if err != nil {
		return 0, err
	}
	if reply == nil {
		return 0, errors.New("pending block is empty")
	}
	if reply.Number == "" {
		latest, err := r.GetBlockNumber()
		if err != nil {
			return 0, err
		}
		return int64(latest) + 1, nil
	}
	return strconv.ParseInt(strings.Replace(reply.Number, "0x", "", -1), 16, 64)
}

func (r *RPCClient) GetBlockByHeight(height int64) (*GetBlockReply, error) {
	params := []interface{}{fmt.Sprintf("0x%x", height), true}
	return r.getBlockBy("eth_getBlockByNumber", params)
}

func (r *RPCClient) GetBlockByHash(hash string) (*GetBlockReply, error) {
	params := []interface{}{hash, true}
	return r.getBlockBy("eth_getBlockByHash", params)
}

func (r *RPCClient) GetUncleByBlockNumberAndIndex(height int64, index int) (*GetBlockReply, error) {
	params := []interface{}{fmt.Sprintf("0x%x", height), fmt.Sprintf("0x%x", index)}
	return r.getBlockBy("eth_getUncleByBlockNumberAndIndex", params)
}

func (r *RPCClient) getBlockBy(method string, params []interface{}) (*GetBlockReply, error) {
	rpcResp, err := r.doPost(r.Url, method, params)
	if err != nil {
		return nil, err
	}
	if rpcResp.Result != nil {
		var reply *GetBlockReply
		err = json.Unmarshal(*rpcResp.Result, &reply)
		return reply, err
	}
	return nil, nil
}

func (r *RPCClient) GetTxReceipt(hash string) (*TxReceipt, error) {
	rpcResp, err := r.doPost(r.Url, "eth_getTransactionReceipt", []string{hash})
	if err != nil {
		return nil, err
	}
	if rpcResp.Result != nil {
		var reply *TxReceipt
		err = json.Unmarshal(*rpcResp.Result, &reply)
		return reply, err
	}
	return nil, nil
}

// GetTxByHash gives the tx as the node knows it: mined (BlockHash set) or waiting to be mined. It gives
// nil when the node does not know the tx (never sent to it, or dropped from its pool).
func (r *RPCClient) GetTxByHash(hash string) (*Tx, error) {
	rpcResp, err := r.doPost(r.Url, "eth_getTransactionByHash", []string{hash})
	if err != nil {
		return nil, err
	}
	if rpcResp.Result != nil {
		var reply *Tx
		err = json.Unmarshal(*rpcResp.Result, &reply)
		return reply, err
	}
	return nil, nil
}

func (r *RPCClient) SubmitBlock(params []string) (bool, error) {
	rpcResp, err := r.doPost(r.Url, "eth_submitWork", params)
	if err != nil {
		return false, err
	}
	if rpcResp.Result == nil {
		return false, errors.New("eth_submitWork answered without a result")
	}
	var reply bool
	err = json.Unmarshal(*rpcResp.Result, &reply)
	return reply, err
}

func (r *RPCClient) GetBalance(address string) (*big.Int, error) {
	rpcResp, err := r.doPost(r.Url, "eth_getBalance", []string{address, "latest"})
	if err != nil {
		return nil, err
	}
	var reply string
	err = json.Unmarshal(*rpcResp.Result, &reply)
	if err != nil {
		return nil, err
	}
	return util.String2Big(reply), err
}

func (r *RPCClient) Sign(from string, s string) (string, error) {
	hash := sha256.Sum256([]byte(s))
	rpcResp, err := r.doPost(r.Url, "eth_sign", []string{from, hexutil.Encode(hash[:])})
	var reply string
	if err != nil {
		return reply, err
	}
	err = json.Unmarshal(*rpcResp.Result, &reply)
	if err != nil {
		return reply, err
	}
	if util.IsZeroHash(reply) {
		err = errors.New("Can't sign message, perhaps account is locked")
	}
	return reply, err
}

func (r *RPCClient) GetPeerCount() (int64, error) {
	rpcResp, err := r.doPost(r.Url, "net_peerCount", nil)
	if err != nil {
		return 0, err
	}
	var reply string
	err = json.Unmarshal(*rpcResp.Result, &reply)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.Replace(reply, "0x", "", -1), 16, 64)
}

func (r *RPCClient) SendTransaction(from, to, gas, gasPrice, value string, autoGas bool) (string, error) {
	params := map[string]string{
		"from":  from,
		"to":    to,
		"value": value,
	}
	if !autoGas {
		params["gas"] = gas
		params["gasPrice"] = gasPrice
	}
	rpcResp, err := r.doPost(r.Url, "eth_sendTransaction", []interface{}{params})
	var reply string
	if err != nil {
		return reply, err
	}
	err = json.Unmarshal(*rpcResp.Result, &reply)
	if err != nil {
		return reply, err
	}
	/* There is an inconsistence in a "standard". Geth returns error if it can't unlock signer account,
	 * but Parity returns zero hash 0x000... if it can't send tx, so we must handle this case.
	 * https://github.com/ethereum/wiki/wiki/JSON-RPC#returns-22
	 */
	if util.IsZeroHash(reply) {
		err = errors.New("transaction is not yet available")
	}
	return reply, err
}

// call asks the node and reads the result into reply. A node that answers without a result (null)
// gives an error, not an empty reply.
func (r *RPCClient) call(method string, params interface{}, reply interface{}) error {
	rpcResp, err := r.doPost(r.Url, method, params)
	if err != nil {
		return err
	}
	if rpcResp.Result == nil || string(*rpcResp.Result) == "null" {
		return fmt.Errorf("%s answered without a result", method)
	}
	return json.Unmarshal(*rpcResp.Result, reply)
}

// GetTransactionCount tells how many transactions address has sent as of block ("latest", "pending"
// or a block number in hex): the nonce of its next transaction there.
func (r *RPCClient) GetTransactionCount(address, block string) (uint64, error) {
	var reply string
	if err := r.call("eth_getTransactionCount", []string{address, block}, &reply); err != nil {
		return 0, err
	}
	return hexutil.DecodeUint64(reply)
}

// GasPrice is the gas price the node would give a transaction it sends itself.
func (r *RPCClient) GasPrice() (*big.Int, error) {
	var reply string
	if err := r.call("eth_gasPrice", []string{}, &reply); err != nil {
		return nil, err
	}
	return hexutil.DecodeBig(reply)
}

// EstimateGas is the gas the node finds a transfer of value (in Wei, hex) from from to to needs.
func (r *RPCClient) EstimateGas(from, to, value string) (uint64, error) {
	var reply string
	params := map[string]string{"from": from, "to": to, "value": value}
	if err := r.call("eth_estimateGas", []interface{}{params}, &reply); err != nil {
		return 0, err
	}
	return hexutil.DecodeUint64(reply)
}

// SignTransaction has the node sign a transfer with the key of from, which has to be unlocked there,
// and gives the signed transaction. Nothing is sent. The amounts are hex quantities.
func (r *RPCClient) SignTransaction(from, to, gas, gasPrice, value, nonce string) (string, error) {
	params := map[string]string{"from": from, "to": to, "gas": gas, "gasPrice": gasPrice, "value": value, "nonce": nonce}
	var reply struct {
		Raw string `json:"raw"`
	}
	if err := r.call("eth_signTransaction", []interface{}{params}, &reply); err != nil {
		return "", err
	}
	if len(reply.Raw) <= 2 {
		return "", errors.New("eth_signTransaction answered without a signed transaction")
	}
	return reply.Raw, nil
}

// SendRawTransaction hands a signed transaction to the node and gives the hash the node answers.
func (r *RPCClient) SendRawTransaction(raw string) (string, error) {
	var reply string
	err := r.call("eth_sendRawTransaction", []string{raw}, &reply)
	return reply, err
}

func (r *RPCClient) doPost(url string, method string, params interface{}) (*JSONRpcResp, error) {
	jsonReq := map[string]interface{}{"jsonrpc": "2.0", "method": method, "params": params, "id": 0}
	data, err := json.Marshal(jsonReq)
	if err != nil {
		r.markSick()
		return nil, err
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(data))
	if err != nil {
		r.markSick()
		return nil, err
	}
	req.Header.Set("Content-Length", (string)(len(data)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := r.client.Do(req)
	if err != nil {
		r.markSick()
		return nil, err
	}
	defer resp.Body.Close()

	var rpcResp *JSONRpcResp
	err = json.NewDecoder(resp.Body).Decode(&rpcResp)
	if err != nil {
		r.markSick()
		return nil, err
	}
	if rpcResp.Error != nil {
		r.markSick()
		return nil, errors.New(rpcResp.Error["message"].(string))
	}
	return rpcResp, err
}

func (r *RPCClient) Check() bool {
	_, err := r.GetWork()
	if err != nil {
		return false
	}
	r.markAlive()
	return !r.Sick()
}

func (r *RPCClient) Sick() bool {
	r.RLock()
	defer r.RUnlock()
	return r.sick
}

func (r *RPCClient) markSick() {
	r.Lock()
	r.sickRate++
	r.successRate = 0
	if r.sickRate >= 5 {
		r.sick = true
	}
	r.Unlock()
}

func (r *RPCClient) markAlive() {
	r.Lock()
	r.successRate++
	if r.successRate >= 5 {
		r.sick = false
		r.sickRate = 0
		r.successRate = 0
	}
	r.Unlock()
}
