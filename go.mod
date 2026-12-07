module github.com/virbicoin/vbc-pool

go 1.25.0

toolchain go1.26.4

require (
	github.com/ethereum/go-ethereum v1.17.3
	github.com/gorilla/mux v1.8.1
	golang.org/x/crypto v0.52.0
	gopkg.in/redis.v3 v3.6.4
)

require (
	github.com/btcsuite/btcd/btcec/v2 v2.2.0 // indirect
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.4.1 // indirect
	github.com/garyburd/redigo v1.6.4 // indirect
	github.com/onsi/ginkgo v1.16.5 // indirect
	github.com/onsi/gomega v1.41.0 // indirect
	golang.org/x/sys v0.45.0 // indirect
	gopkg.in/bsm/ratelimit.v1 v1.0.0-20170922094635-f56db5e73a5e // indirect
)

replace github.com/ethereum/go-ethereum => github.com/virbicoin/go-virbicoin v1.10.26
