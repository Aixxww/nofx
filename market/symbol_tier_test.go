package market

import "testing"

func TestIsBTCOrETH_ExactBaseRejectsETHFIAndBTCDOM(t *testing.T) {
	positives := []string{
		"BTC",
		"btc",
		" BTCUSDT ",
		"btcusdt",
		"BTC-USDC",
		"btc-usdc",
		"BTCUSDC",
		"BTC_USDT",
		"BTC-USDT-SWAP",
		"BTC/USDT:USDT",
		"BTCUSD",
		"ETH",
		"eth",
		"ETHUSDT",
		"ETH-USDC",
		"ETHUSDC",
		"ETH_USDT",
		"ETH-USDT-SWAP",
		"ETH/USDT:USDT",
		"ETHUSD",
	}
	for _, sym := range positives {
		if !IsBTCOrETH(sym) {
			t.Errorf("IsBTCOrETH(%q) = false, want true", sym)
		}
	}

	negatives := []string{
		"",
		"   ",
		"ALL",
		"USDT",
		"USDC",
		"ETHFIUSDT",
		"ETHFI",
		"ETHFI-USDC",
		"ETHWUSDT",
		"ETHW",
		"ETHW-USDT",
		"ETHBTC",
		"ETH-BTC",
		"BTCDOMUSDT",
		"BTCDOM",
		"BTCDOM-USDT",
		"BTCSTUSDT",
		"WBTCUSDT",
		"STETHUSDT",
		"1000ETHUSDT",
		"SOLUSDT",
		"xyz:TSLA",
		"xyz:BTC",
	}
	for _, sym := range negatives {
		if IsBTCOrETH(sym) {
			t.Errorf("IsBTCOrETH(%q) = true, want false", sym)
		}
	}
}
