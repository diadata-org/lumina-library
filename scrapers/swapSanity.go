package scrapers

import (
	"math"
	"math/big"
	"strconv"
	"sync"

	"github.com/diadata-org/lumina-library/utils"
	"github.com/ethereum/go-ethereum/common"
)

// Sanity checks for swaps on Uniswap-type DEXs.
//
//  1. Rounding check (all Uniswap-type pools): swap amounts are integers in the
//     tokens' smallest unit and the pool rounds each side by up to ~1 unit. The
//     relative error of the price |amount1/amount0| is therefore bounded by
//     ~1/min(|amount0|, |amount1|) (raw units). Swaps where either side is below
//     DEX_SWAP_MIN_RAW_AMOUNT are dropped. The default 10_000 bounds the rounding
//     error to ~1bp. Decimals don't matter here, as rounding happens in raw units.
//     Note the threshold is global: in economic terms, 10_000 raw units are 0.01 USDC
//     (6 decimals) but $100 for a 2-decimal stablecoin (e.g. GUSD), where it drops most
//     retail flow.
//
//  2. Price deviation check (concentrated liquidity pools, i.e. V3/V4): the Swap
//     event's sqrtPriceX96 is the pool price AFTER the swap. Hence, the price after
//     the previous swap is the pool price BEFORE the current swap (liquidity changes
//     do not move the price in V3/V4). The execution price may deviate from this
//     pre-swap price by the fee plus about half the price impact. Swaps deviating by
//     more than fee + DEX_SWAP_MAX_PRICE_DEVIATION are dropped. The first swap seen on
//     a pool cannot be checked.
//     Curve emits no pool price, so the Curve scraper instead probes get_dy with a small
//     amount at the block before the swap (see curveProbeAmount/curveSpotDeviation). As
//     get_dy includes the fee, the same DEX_SWAP_MAX_PRICE_DEVIATION applies without a
//     fee allowance.
//
//     This is an OUTLIER FILTER for single swaps: it catches data errors (decimals,
//     token order) and the individual swap with extreme price impact. It is NOT a
//     defense against price manipulation: the reference moves with the pool, so after
//     a manipulating swap (which is dropped) all following swaps are compared with the
//     manipulated pool price and pass until arbitrage restores it. Manipulation
//     resistance must come from elsewhere (TWAP, liquidity weighting, cross-venue
//     metafilters).
//
// All checks run after the pool's liveness timestamp is updated, so dropped swaps
// still count as activity for the watchdog: they prove that the subscription is alive.

const (
	defaultMinRawAmount      = 10_000
	defaultMaxPriceDeviation = 0.05
)

var (
	swapMinRawAmount      = big.NewInt(defaultMinRawAmount)
	swapMaxPriceDeviation = defaultMaxPriceDeviation
	swapSanityOnce        sync.Once
	q96                   = new(big.Float).SetInt(new(big.Int).Lsh(big.NewInt(1), 96))
)

// swapSanityConfig returns the thresholds, reading them from the environment on first use.
// Loaded lazily (not in init()) so the package logger is guaranteed to be initialized.
func swapSanityConfig() (minRawAmount *big.Int, maxPriceDeviation float64) {
	swapSanityOnce.Do(loadSwapSanityConfig)
	return swapMinRawAmount, swapMaxPriceDeviation
}

func loadSwapSanityConfig() {
	if v := utils.Getenv("DEX_SWAP_MIN_RAW_AMOUNT", ""); v != "" {
		n, ok := new(big.Int).SetString(v, 10)
		if ok && n.Sign() >= 0 {
			swapMinRawAmount = n
		} else {
			log.Warnf("invalid DEX_SWAP_MIN_RAW_AMOUNT=%q, using default %d", v, defaultMinRawAmount)
		}
	}
	if v := utils.Getenv("DEX_SWAP_MAX_PRICE_DEVIATION", ""); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err == nil && f >= 0 && !math.IsInf(f, 0) {
			swapMaxPriceDeviation = f
		} else {
			log.Warnf("invalid DEX_SWAP_MAX_PRICE_DEVIATION=%q, using default %v", v, defaultMaxPriceDeviation)
		}
	}
}

// hasRoundingPrecision returns true if both raw amounts are at least minRaw in
// absolute value, i.e. the price derived from them is not distorted by rounding.
func hasRoundingPrecision(amount0, amount1, minRaw *big.Int) bool {
	if amount0 == nil || amount1 == nil {
		return false
	}
	return new(big.Int).Abs(amount0).Cmp(minRaw) >= 0 &&
		new(big.Int).Abs(amount1).Cmp(minRaw) >= 0
}

// isUnidirectionalV2 reports whether a V2-type Swap event is a plain trade: one token in and
// the other token out, with the remaining two legs zero.
//
// The pair only checks its invariant on the net balances, so a flash swap that repays inside
// the callback can set three or four legs. Two of them alone then give an arbitrary price and
// volume at the cost of the flash fee, so such events are not trades for pricing purposes.
func isUnidirectionalV2(amount0In, amount0Out, amount1In, amount1Out *big.Int) bool {
	nonzero := func(x *big.Int) bool { return x != nil && x.Sign() != 0 }
	sellToken0 := nonzero(amount0In) && nonzero(amount1Out) && !nonzero(amount0Out) && !nonzero(amount1In)
	sellToken1 := nonzero(amount1In) && nonzero(amount0Out) && !nonzero(amount0In) && !nonzero(amount1Out)
	return sellToken0 || sellToken1
}

// isUnidirectionalV2Float is isUnidirectionalV2 for amounts already scaled by decimals.
func isUnidirectionalV2Float(amount0In, amount0Out, amount1In, amount1Out float64) bool {
	sellToken0 := amount0In != 0 && amount1Out != 0 && amount0Out == 0 && amount1In == 0
	sellToken1 := amount1In != 0 && amount0Out != 0 && amount0In == 0 && amount1Out == 0
	return sellToken0 || sellToken1
}

// v2PriceAmounts returns the raw amounts that determine the price of a V2-type swap,
// consistent with getSwapDataV2/getSwapDataAero. It returns (nil, nil) for a swap that isn't
// unidirectional (see isUnidirectionalV2).
func v2PriceAmounts(amount0In, amount0Out, amount1In, amount1Out *big.Int) (amount0, amount1 *big.Int) {
	if !isUnidirectionalV2(amount0In, amount0Out, amount1In, amount1Out) {
		return nil, nil
	}
	if amount0In == nil || amount0In.Sign() == 0 {
		return amount0Out, amount1In
	}
	return amount0In, amount1Out
}

// sqrtPriceX96ToPrice converts sqrtPriceX96 into the price of token0 in units of
// token1, scaled by the tokens' decimals. This is the same quantity as
// |amount1/amount0| for scaled amounts.
func sqrtPriceX96ToPrice(sqrtPriceX96 *big.Int, decimals0, decimals1 uint8) float64 {
	if sqrtPriceX96 == nil || sqrtPriceX96.Sign() <= 0 {
		return 0
	}
	sp := new(big.Float).SetPrec(256).SetInt(sqrtPriceX96)
	sp.Quo(sp, q96)
	price := new(big.Float).SetPrec(256).Mul(sp, sp)

	exp := int64(decimals0) - int64(decimals1)
	scale := new(big.Float).SetPrec(256).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(absInt64(exp)), nil))
	if exp >= 0 {
		price.Mul(price, scale)
	} else {
		price.Quo(price, scale)
	}
	f, _ := price.Float64()
	return f
}

// checkPriceDeviation compares the execution price of a swap with the pool price
// before the swap. fee is the pool fee as a fraction (e.g. 0.003 for 0.3%).
// It returns the relative deviation and whether it is within fee + maxDeviation.
func checkPriceDeviation(execPrice, prePrice, fee, maxDeviation float64) (deviation float64, ok bool) {
	if prePrice <= 0 || math.IsNaN(prePrice) || math.IsInf(prePrice, 0) ||
		execPrice <= 0 || math.IsNaN(execPrice) || math.IsInf(execPrice, 0) {
		return math.Inf(1), false
	}
	deviation = math.Abs(execPrice/prePrice - 1)
	// When selling token1, the fee enters as 1/(1-fee), which is slightly more than fee.
	feeAllowance := fee
	if fee > 0 && fee < 1 {
		feeAllowance = fee / (1 - fee)
	}
	return deviation, deviation <= feeAllowance+maxDeviation
}

// feeToFraction converts a V3/V4 fee in hundredths of a bip (1e-6) into a fraction.
func feeToFraction(fee *big.Int) float64 {
	if fee == nil || !fee.IsInt64() {
		return 0
	}
	return float64(fee.Int64()) / 1e6 // uint24 on-chain, always fits
}

// poolPriceTracker keeps the last observed post-swap sqrtPriceX96 per pool.
type poolPriceTracker struct {
	mu   sync.Mutex
	last map[common.Address]*big.Int
}

// swap stores sqrtPriceX96 as the latest price of pool and returns the previously
// stored price (nil if none). The price must be recorded for every swap, including
// those that are dropped, as the pool state changes regardless.
func (t *poolPriceTracker) swap(pool common.Address, sqrtPriceX96 *big.Int) (prev *big.Int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.last == nil {
		t.last = make(map[common.Address]*big.Int)
	}
	prev = t.last[pool]
	if sqrtPriceX96 != nil && sqrtPriceX96.Sign() > 0 {
		t.last[pool] = new(big.Int).Set(sqrtPriceX96)
	}
	return prev
}

// remove deletes the stored price of pool.
func (t *poolPriceTracker) remove(pool common.Address) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.last, pool)
}

func absInt64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
