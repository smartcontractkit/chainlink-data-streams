package evm

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/shopspring/decimal"

	"github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
)

// FeeScalingFactor indicates the multiplier applied to fees.
// e.g. for a 1e18 multiplier, a LINK fee of 7.42 will be represented as 7.42e18
// This is what will be baked into the report for use on-chain.
var FeeScalingFactor = decimal.NewFromInt(1e18)

// NOTE: Inexact divisions will have this degree of precision
const Precision int32 = 18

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

// maxBaseUSDFeeExponent bounds the exponent of a channel's baseUSDFee.
//
// Every report divides the fee by a price, scales it by FeeScalingFactor and
// converts it to an integer, in time and memory that grow with the size of the
// result. A decimal keeps its exponent apart from its digits, so a fee written
// "1e400000" is eight bytes of opts and takes 12 ms per report. Bounded here
// and in its coefficient like an observed value, a fee scales to a few hundred
// bits at most.
const maxBaseUSDFeeExponent = 40

// verifyBaseUSDFee checks that fee is non-negative and within the bounds of
// maxBaseUSDFeeExponent and protocol.MaxDecimalCoefficientBits.
func verifyBaseUSDFee(fee decimal.Decimal) error {
	if fee.IsNegative() {
		return errors.New("baseUSDFee must be non-negative")
	}
	if exp := fee.Exponent(); exp > maxBaseUSDFeeExponent || exp < -maxBaseUSDFeeExponent {
		return fmt.Errorf("baseUSDFee exponent must be within ±%d; got: %d", maxBaseUSDFeeExponent, exp)
	}
	if bits := fee.Coefficient().BitLen(); bits > protocol.MaxDecimalCoefficientBits {
		return fmt.Errorf("baseUSDFee coefficient must be at most %d bits; got: %d", protocol.MaxDecimalCoefficientBits, bits)
	}
	return nil
}
