# lumina-library
Library support for diadata decentral feeders.

## DEX swap filters

DEX scrapers drop individual swaps whose price is unreliable. Both thresholds are global and
read from the environment on first use.

| Variable | Default | Applies to | Effect |
|---|---|---|---|
| `DEX_SWAP_MIN_RAW_AMOUNT` | `10000` | UniswapV2/V3/V4, PancakeswapV3, Aerodrome, Curve | Drops swaps where either amount is below this many raw units (smallest token unit), because rounding distorts their price by up to ~1/amount (~1bp at the default). |
| `DEX_SWAP_MAX_PRICE_DEVIATION` | `0.05` | UniswapV3/V4, PancakeswapV3, Aerodrome Slipstream, Curve | Drops swaps whose price deviates from the pool price before the swap by more than this fraction. V3/V4 add the pool fee on top; Curve compares with `get_dy` at the previous block, which includes the fee. |

Notes:

- The raw-amount threshold ignores token value. 10000 raw units are 0.01 USDC (6 decimals)
  but $100 for a 2-decimal token such as GUSD, where the default drops most retail swaps.
- The deviation check is an outlier filter (data errors, single high-impact swaps). It does
  not protect against price manipulation: after a manipulating swap, later swaps are
  compared with the manipulated pool price and pass.
- Dropped swaps still refresh the scraper watchdog, so pools with only filtered swaps are
  not restarted.
