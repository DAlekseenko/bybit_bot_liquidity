package model

import (
	"math/big"
	"strings"
	"testing"
)

// TestParseCanonicalRatio закрепляет дроби без потери точности и предел битности модели.
func TestParseCanonicalRatio(t *testing.T) {
	last := new(big.Int).Lsh(big.NewInt(1), 4095).String()
	for _, pair := range [][2]string{{"0", "1"}, {"-1", "3"}, {last, "3"}, {"1", last}} {
		x, err := ParseCanonicalRatio(pair[0], pair[1])
		n, d, e := x.CanonicalRatio()
		if err != nil || e != nil || n != pair[0] || d != pair[1] {
			t.Fatal("ratio roundtrip", err, e)
		}
	}
	for _, pair := range [][2]string{{"", "1"}, {"+1", "3"}, {"00", "1"}, {"-0", "1"}, {"2", "6"}, {"0", "2"}, {"1", "-2"}, {"1", "0"}, {"1", "03"}, {"1", strings.Repeat("1", 1300)}, {new(big.Int).Lsh(big.NewInt(1), 4096).String(), "3"}} {
		if _, err := ParseCanonicalRatio(pair[0], pair[1]); err == nil {
			t.Fatal("accepted invalid ratio")
		}
	}
}
