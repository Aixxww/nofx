package coinank_api

import "testing"

func TestParseCoinankKlineRowsRejectsShortRowWithoutPanic(t *testing.T) {
	if _, err := parseCoinankKlineRows([][]float64{{1, 2, 3}}); err == nil {
		t.Fatal("expected error on short CoinAnk kline row (<9 elements), got nil")
	}

	got, err := parseCoinankKlineRows([][]float64{{1700000000000, 1700000300000, 100, 101, 102, 99, 50, 5000, 12}})
	if err != nil {
		t.Fatalf("unexpected error on valid 9-element row: %v", err)
	}
	if len(got) != 1 || got[0].Open != 100 || got[0].Close != 101 || got[0].Count != 12 {
		t.Fatalf("unexpected parsed kline: %+v", got)
	}
}
