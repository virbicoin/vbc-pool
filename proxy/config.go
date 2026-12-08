package proxy

import (
	"errors"
	"fmt"

	"github.com/virbicoin/vbc-pool/api"
	"github.com/virbicoin/vbc-pool/payouts"
	"github.com/virbicoin/vbc-pool/policy"
	"github.com/virbicoin/vbc-pool/storage"
)

type Config struct {
	Name                  string           `json:"name"`
	Proxy                 Proxy            `json:"proxy"`
	Api                   api.ApiConfig    `json:"api"`
	Faucet                api.FaucetConfig `json:"faucet"`
	Upstream              []Upstream       `json:"upstream"`
	UpstreamCheckInterval string           `json:"upstreamCheckInterval"`

	Threads int `json:"threads"`

	Coin  string         `json:"coin"`
	Redis storage.Config `json:"redis"`

	BlockUnlocker payouts.UnlockerConfig `json:"unlocker"`
	Payouts       payouts.PayoutsConfig  `json:"payouts"`
}

type Proxy struct {
	Enabled              bool   `json:"enabled"`
	Listen               string `json:"listen"`
	LimitHeadersSize     int    `json:"limitHeadersSize"`
	LimitBodySize        int64  `json:"limitBodySize"`
	BehindReverseProxy   bool   `json:"behindReverseProxy"`
	BlockRefreshInterval string `json:"blockRefreshInterval"`
	Difficulty           int64  `json:"difficulty"`
	StateUpdateInterval  string `json:"stateUpdateInterval"`
	HashrateExpiration   string `json:"hashrateExpiration"`

	Policy policy.Config `json:"policy"`

	MaxFails    int64 `json:"maxFails"`
	HealthCheck bool  `json:"healthCheck"`

	Stratum Stratum `json:"stratum"`

	// Ports lets one process serve several mining ports, each with its own share difficulty.
	// It replaces listen, difficulty and stratum.listen, which describe a single port.
	Ports []Port `json:"ports"`
}

type Stratum struct {
	Enabled bool   `json:"enabled"`
	Listen  string `json:"listen"`
	Timeout string `json:"timeout"`
	MaxConn int    `json:"maxConn"` // for each stratum port
}

// Port is one mining port: the share difficulty its miners work to, and where it listens for
// stratum and for HTTP mining. A port needs at least one of the two.
type Port struct {
	Difficulty int64  `json:"difficulty"`
	Stratum    string `json:"stratum"`
	Http       string `json:"http"`
}

// MiningPorts gives the ports to open: proxy.ports, or, in a config without it, the one port
// that listen, difficulty and stratum.listen describe.
func (p *Proxy) MiningPorts() ([]Port, error) {
	if len(p.Ports) == 0 {
		port := Port{Difficulty: p.Difficulty, Http: p.Listen}
		if p.Stratum.Enabled {
			port.Stratum = p.Stratum.Listen
		}
		if port.Difficulty <= 0 {
			return nil, errors.New("proxy.difficulty must be above 0")
		}
		return []Port{port}, nil
	}
	if p.Listen != "" || p.Difficulty != 0 || p.Stratum.Listen != "" {
		return nil, errors.New("proxy.ports replaces proxy.listen, proxy.difficulty and proxy.stratum.listen: remove them")
	}
	for i, port := range p.Ports {
		switch {
		case port.Difficulty <= 0:
			return nil, fmt.Errorf("proxy.ports[%d]: difficulty must be above 0", i)
		case port.Stratum == "" && port.Http == "":
			return nil, fmt.Errorf("proxy.ports[%d]: give stratum, http or both", i)
		case port.Stratum != "" && !p.Stratum.Enabled:
			return nil, fmt.Errorf("proxy.ports[%d]: stratum %s is set but proxy.stratum.enabled is false", i, port.Stratum)
		}
	}
	return p.Ports, nil
}

type Upstream struct {
	Name    string `json:"name"`
	Url     string `json:"url"`
	Timeout string `json:"timeout"`
}
