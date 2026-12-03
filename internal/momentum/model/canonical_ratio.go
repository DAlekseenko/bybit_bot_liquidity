package model

import "math/big"

// ParseCanonicalRatio читает точную сокращённую дробь в пределах Decimal.
func ParseCanonicalRatio(numerator, denominator string) (Decimal, error) {
	// 4096 бит занимают не более 1234 десятичных цифр и отдельного минуса.
	if len(numerator) > 1235 || len(denominator) > 1234 {
		return Decimal{}, errDecimal
	}
	n, okN := new(big.Int).SetString(numerator, 10)
	d, okD := new(big.Int).SetString(denominator, 10)
	if !okN || !okD || d.Sign() <= 0 || n.BitLen() > maxDecimalBits || d.BitLen() > maxDecimalBits {
		return Decimal{}, errDecimal
	}
	value := new(big.Rat).SetFrac(n, d)
	if value.Num().String() != numerator || value.Denom().String() != denominator {
		return Decimal{}, errDecimal
	}
	return Decimal{value}, nil
}
