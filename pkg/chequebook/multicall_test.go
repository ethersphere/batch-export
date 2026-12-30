package chequebook

import (
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

func TestSelectors(t *testing.T) {
	t.Parallel()

	for method, want := range map[string]string{
		"aggregate3":    "0x82ad56cb",
		"issuer":        "0x1d143848",
		"liquidBalance": "0xb7ec1a33",
	} {
		if got := hexutil.Encode(contractsABI.Methods[method].ID); got != want {
			t.Errorf("%s has selector %s, want %s", method, got, want)
		}
	}
}
