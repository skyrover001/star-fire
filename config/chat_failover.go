package configs

import (
	"encoding/json"
	"log"
	"strconv"
)

// Bindings are operator assertions, never populated from a node's error frame.
type ChatSupplyBinding struct {
	Provider          string `json:"provider"`
	Domain            string `json:"domain"`
	OwnerID           string `json:"owner_id"`
	Credential        string `json:"credential_ref"`
	CredentialVersion string `json:"credential_version"`
	Billing           string `json:"billing_ref"`
	Quota             string `json:"quota_ref"`
	Rate              string `json:"rate_ref"`
	RatePerModel      bool   `json:"rate_per_model"`
	QuotaPerModel     bool   `json:"quota_per_model"`
	AllEngines        bool   `json:"all_engines"`
}

func loadChatBindings(raw string) map[string]ChatSupplyBinding {
	var bindings map[string]ChatSupplyBinding
	if err := json.Unmarshal([]byte(raw), &bindings); err != nil {
		log.Print("invalid CHAT_FAILOVER_BINDINGS: enforce dispatch is disabled")
		return nil
	}
	return bindings
}

func failoverPercent(raw string) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > 100 {
		log.Print("invalid CHAT_FAILOVER_PERCENT: enforce dispatch is disabled")
		return 0
	}
	return n
}
