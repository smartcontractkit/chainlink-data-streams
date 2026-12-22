package evm

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/shopspring/decimal"
)

// FeeScalingFactor indicates the multiplier applied to fees.
// e.g. for a 1e18 multiplier, a LINK fee of 7.42 will be represented as 7.42e18
// This is what will be baked into the report for use on-chain.
var FeeScalingFactor = decimal.NewFromInt(1e18)

// NOTE: Inexact divisions will have this degree of precision
const Precision int32 = 18

// MaxBaseUSDFee limits the baseUSDFee channel opt, in USD.
var MaxBaseUSDFee = decimal.NewFromInt(1_000_000)

// maxBaseUSDFeeExponent is the largest exponent of a nonzero baseUSDFee at or
// below MaxBaseUSDFee: any nonzero coefficient with a larger one exceeds it.
const maxBaseUSDFeeExponent = 6

// CalculateFee outputs a fee in wei according to the formula: baseUSDFee / tokenPriceInUSD
func CalculateFee(tokenPriceInUSD decimal.Decimal, baseUSDFee decimal.Decimal) *big.Int {
	if baseUSDFee.IsZero() || baseUSDFee.IsNegative() || tokenPriceInUSD.IsZero() || tokenPriceInUSD.IsNegative() {
		// zero fee if token price or base fee is zero
		// if either fee should somehow be negative, also, return zero
		return big.NewInt(0)
	}

	// fee denominated in token
	fee := baseUSDFee.DivRound(tokenPriceInUSD, Precision)

	// fee scaled up
	fee = fee.Mul(FeeScalingFactor)

	return fee.BigInt()
}

// verifyBaseUSDFee rejects a baseUSDFee that is negative, above MaxBaseUSDFee
// or with more than Precision decimal places. The exponent is checked before
// the comparison because comparing rescales by the exponent gap.
func verifyBaseUSDFee(fee decimal.Decimal) error {
	if fee.IsNegative() {
		return errors.New("baseUSDFee must be non-negative")
	}
	if fee.IsZero() {
		return nil
	}
	if exp := fee.Exponent(); exp < -Precision {
		return fmt.Errorf("baseUSDFee has more than %d decimal places (exponent %d)", Precision, exp)
	} else if exp > maxBaseUSDFeeExponent || fee.GreaterThan(MaxBaseUSDFee) {
		return fmt.Errorf("baseUSDFee exceeds the maximum of %s", MaxBaseUSDFee)
	}
	return nil
}
