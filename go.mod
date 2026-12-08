module github.com/virbicoin/vbc-pool

go 1.26.0

toolchain go1.26.4

require (
	github.com/ethereum/go-ethereum v1.17.3
	github.com/gorilla/mux v1.8.1
	github.com/redis/go-redis/v9 v9.24.1
	golang.org/x/crypto v0.52.0
)

require (
	github.com/btcsuite/btcd/btcec/v2 v2.2.0 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

replace github.com/ethereum/go-ethereum => github.com/virbicoin/go-virbicoin v1.10.26
