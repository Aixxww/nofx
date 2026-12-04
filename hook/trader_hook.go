package hook

import (
	"log"

	"github.com/adshao/go-binance/v2/futures"
)

type NewBinanceTraderResult struct {
	Err    error
	Client *futures.Client
}

func (r *NewBinanceTraderResult) Error() error {
	if r.Err != nil {
		log.Printf("⚠️ Error executing NewBinanceTraderResult: %v", r.Err)
	}
	return r.Err
}

func (r *NewBinanceTraderResult) GetResult() *futures.Client {
	r.Error()
	return r.Client
}
