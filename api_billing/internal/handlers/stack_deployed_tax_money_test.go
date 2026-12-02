//go:build stack_verify

package handlers_test

import (
	"testing"

	billingtax "frameworks/api_billing/internal/tax"
)

func TestStackCryptoTaxRetainedNativeMoney(t *testing.T) {
	usd := billingtax.AdvanceMoney{Currency: "USD", RateBPS: 2100, NetOriginal: 550, VATOriginal: 116, GrossOriginal: 666, NetEUR: 501, VATEUR: 105, GrossEUR: 606}
	wrongNative := usd
	wrongNative.VATOriginal--
	eur := billingtax.AdvanceMoney{Currency: "EUR", RateBPS: 2100, NetOriginal: 500, VATOriginal: 105, GrossOriginal: 605, NetEUR: 500, VATEUR: 105, GrossEUR: 605}
	zero := billingtax.AdvanceMoney{Currency: "USD", NetOriginal: 549, GrossOriginal: 549, NetEUR: 500, GrossEUR: 500}
	for _, tc := range []struct {
		name            string
		net, vat, gross int64
		money           *billingtax.AdvanceMoney
		units           string
		rate            int64
		wantError       bool
	}{
		{"EUR VAT follows converted net", 501, 105, 606, &usd, "1.0989", 2100, false},
		{"EUR totals changed", 500, 105, 605, &usd, "1.0989", 2100, true},
		{"native tax changed", 501, 105, 606, &wrongNative, "1.0989", 2100, true},
		{"FX changed", 501, 105, 606, &usd, "1.25", 2100, true},
		{"missing retained evidence", 501, 105, 606, nil, "1.0989", 2100, true},
		{"identity rate", 500, 105, 605, &eur, "1", 2100, false},
		{"zero tax", 500, 0, 500, &zero, "1.0989", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStackCryptoTaxMoney(tc.net, tc.vat, tc.gross, tc.money, tc.units, tc.rate)
			if (err != nil) != tc.wantError {
				t.Fatalf("retained native-currency tax check: %v, want error=%v", err, tc.wantError)
			}
		})
	}
}

func TestStackCryptoTaxUsesTheRetainedEURNet(t *testing.T) {
	for _, tc := range []struct {
		name      string
		money     billingtax.AdvanceMoney
		units     string
		wantError bool
	}{
		{"locked ECB rounding", billingtax.AdvanceMoney{Currency: "USD", RateBPS: 2100, NetOriginal: 545, VATOriginal: 114, GrossOriginal: 659, NetEUR: 500, VATEUR: 105, GrossEUR: 605}, "1.0907", false},
		{"VAT follows rounded EUR net", billingtax.AdvanceMoney{Currency: "USD", RateBPS: 2100, NetOriginal: 550, VATOriginal: 116, GrossOriginal: 666, NetEUR: 501, VATEUR: 105, GrossEUR: 606}, "1.0989", false},
		{"independent gross conversion changes the EUR net", billingtax.AdvanceMoney{Currency: "USD", RateBPS: 2100, NetOriginal: 545, VATOriginal: 114, GrossOriginal: 659, NetEUR: 499, VATEUR: 105, GrossEUR: 604}, "1.0907", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStackCryptoTaxMoney(tc.money.NetEUR, tc.money.VATEUR, tc.money.GrossEUR, &tc.money, tc.units, 2100)
			if (err != nil) != tc.wantError {
				t.Errorf("EUR net tax check: %v, want error=%v", err, tc.wantError)
			}
		})
	}
}
