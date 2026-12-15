package market

import "strings"

var usdQuoteSuffixes = []string{
	"USDT",
	"USDC",
	"FDUSD",
	"BUSD",
	"USD",
}

// IsBTCOrETH reports whether symbol resolves to exact base asset "BTC" or "ETH"
// (e.g. "BTCUSDT", "BTC-USDC", "BTC", "ETHUSDT", "ETH-USDC", "ETH").
// Altcoins or indices whose tickers merely share a prefix or substring
// (e.g. "ETHFIUSDT", "ETHWUSDT", "BTCDOMUSDT", "WBTCUSDT", "STETHUSDT")
// return false.
func IsBTCOrETH(symbol string) bool {
	base := extractExactCryptoBase(symbol)
	return base == "BTC" || base == "ETH"
}

func extractExactCryptoBase(symbol string) string {
	s := strings.ToUpper(strings.TrimSpace(symbol))
	if s == "" || strings.HasPrefix(s, "XYZ:") {
		return ""
	}

	// Strip perpetual contract suffixes before splitting on pair delimiters.
	for _, tag := range []string{"-SWAP", "_SWAP", "-PERP", "_PERP", ":USDT", ":USDC", ":USD"} {
		if strings.HasSuffix(s, tag) && len(s) > len(tag) {
			s = strings.TrimSuffix(s, tag)
			break
		}
	}

	// If explicit pair separator exists (e.g. "BTC-USDC", "ETH_USDT", "BTC/USDT"),
	// extract the base leg only when the quote leg is a recognized USD/perp quote.
	if strings.ContainsAny(s, "-_/") {
		parts := strings.FieldsFunc(s, func(r rune) bool {
			return r == '-' || r == '_' || r == '/'
		})
		if len(parts) == 2 {
			for _, q := range usdQuoteSuffixes {
				if parts[1] == q {
					return parts[0]
				}
			}
			if parts[1] == "PERP" {
				return parts[0]
			}
		}
		return ""
	}

	// Concatenated ticker (e.g. "BTCUSDT", "ETHFIUSDT", "BTCDOMUSDT", "BTC"):
	// strip at most one trailing USD-family quote suffix.
	for _, suffix := range usdQuoteSuffixes {
		if strings.HasSuffix(s, suffix) && len(s) > len(suffix) {
			return strings.TrimSuffix(s, suffix)
		}
	}
	return s
}
