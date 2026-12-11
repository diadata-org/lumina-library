package scrapers

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"sync"
	"time"

	PancakeswapV3Pair "github.com/diadata-org/lumina-library/contracts/pancakeswapv3"
	UniswapV3Pair "github.com/diadata-org/lumina-library/contracts/uniswapv3/uniswapV3Pair"
	"github.com/diadata-org/lumina-library/models"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/event"
)

type UniV3Pair struct {
	Token0      models.Asset
	Token1      models.Asset
	ForeignName string
	Address     common.Address
	Order       int
	Divisor0    *big.Float
	Divisor1    *big.Float
	Fee         float64 // pool fee as a fraction, e.g. 0.003 for 0.3%
}

type UniswapV3Swap struct {
	ID        string
	Timestamp int64
	Pair      UniV3Pair
	Amount0   float64
	Amount1   float64
}

type UniswapV3Scraper struct {
	base    *BaseDEXScraper
	poolMap map[common.Address]UniV3Pair
	prices  poolPriceTracker // last post-swap sqrtPriceX96 per pool
}

// implements DEXHooks
type uniswapV3Hooks struct {
	s            *UniswapV3Scraper
	exchangeName string
}

func NewUniswapV3Scraper(
	ctx context.Context,
	exchangeName string,
	blockchain string,
	pools []models.Pool,
	tradesChannel chan models.Trade,
	branchMarketConfig string,
	wg *sync.WaitGroup,
) *UniswapV3Scraper {
	s := &UniswapV3Scraper{
		poolMap: make(map[common.Address]UniV3Pair),
	}
	hooks := &uniswapV3Hooks{
		s:            s,
		exchangeName: exchangeName,
	}

	// BaseDEXScraper handles:
	//  - initialize exchange / WS client
	//  - subscribe/unsubscribe/watchdog logic
	//  - dynamically add/remove pools from config file
	s.base = NewBaseDEXScraper(ctx, exchangeName, blockchain, hooks, pools, tradesChannel, branchMarketConfig, wg)
	log.Infof("Started %s scraper.", exchangeName)
	return s
}

// 1) ExchangeName

func (h *uniswapV3Hooks) ExchangeName() string {
	return h.exchangeName
}

// 2) EnsurePair: create / update poolMap, return addr + watchdogDelay

func (h *uniswapV3Hooks) EnsurePair(
	ctx context.Context,
	base *BaseDEXScraper,
	pool models.Pool,
	lock *sync.RWMutex,
) (addr common.Address, watchdogDelay int64, err error) {
	s := h.s
	addr = common.HexToAddress(pool.Address)

	lock.Lock()
	pair, ok := s.poolMap[addr]
	lock.Unlock()

	if !ok {
		caller, err := UniswapV3Pair.NewUniswapV3PairCaller(addr, base.RESTClient())
		if err != nil {
			return addr, 0, err
		}

		token0Addr, err := caller.Token0(&bind.CallOpts{})
		if err != nil {
			return addr, 0, err
		}
		token1Addr, err := caller.Token1(&bind.CallOpts{})
		if err != nil {
			return addr, 0, err
		}
		// The fee only feeds the price deviation check, so a failure must not stop scraping.
		// With fee 0 the check is stricter by the fee, which DEX_SWAP_MAX_PRICE_DEVIATION covers.
		fee, err := caller.Fee(&bind.CallOpts{})
		if err != nil {
			log.Warnf("%s - could not read fee of pool %s, using 0 for the deviation check: %v", h.ExchangeName(), addr.Hex(), err)
			fee = big.NewInt(0)
		}

		t0, err := models.GetAsset(token0Addr, base.exchange.Blockchain, base.RESTClient())
		if err != nil {
			return addr, 0, err
		}
		t1, err := models.GetAsset(token1Addr, base.exchange.Blockchain, base.RESTClient())
		if err != nil {
			return addr, 0, err
		}

		d0 := new(big.Float).SetFloat64(math.Pow10(int(t0.Decimals)))
		d1 := new(big.Float).SetFloat64(math.Pow10(int(t1.Decimals)))

		pair = UniV3Pair{
			Token0:   t0,
			Token1:   t1,
			Address:  addr,
			Order:    pool.Order,
			Divisor0: d0,
			Divisor1: d1,
			Fee:      feeToFraction(fee),
		}

		lock.Lock()
		s.poolMap[addr] = pair
		lock.Unlock()
	} else {
		pair.Order = pool.Order
		lock.Lock()
		s.poolMap[addr] = pair
		lock.Unlock()
	}

	watchdogDelay = pool.WatchDogDelay
	return addr, watchdogDelay, nil
}

// 3) StartStream: start the event subscription + processing logic for a single pool.
func (h *uniswapV3Hooks) StartStream(
	ctx context.Context,
	base *BaseDEXScraper,
	addr common.Address,
	tradesChan chan models.Trade,
	lock *sync.RWMutex,
) {
	s := h.s

	// get pair from poolMap
	lock.RLock()
	pair, ok := s.poolMap[addr]
	lock.RUnlock()
	if !ok {
		log.Warnf("%s - StartStream: pool %s not found in poolMap", h.ExchangeName(), addr.Hex())
		return
	}

	log.Infof("%s - subscribe to %s with pair %s",
		h.ExchangeName(), addr.Hex(), pair.Token0.Symbol+"-"+pair.Token1.Symbol)

	// A (re)subscription may follow a gap with missed swaps, so the last known pool price
	// is no valid pre-swap reference anymore.
	s.prices.remove(addr)

	sink, sub, err := s.GetAnySwapsChannel(base, addr)
	if err != nil {
		log.Errorf("%s - error fetching swaps channel for %s: %v", h.ExchangeName(), addr.Hex(), err)
		return
	}

	go func() {
		for {
			switch ch := sink.(type) {

			case chan *UniswapV3Pair.UniswapV3PairSwap:
				select {
				case rawSwap, ok := <-ch:
					if !ok {
						log.Debugf("%s - swaps channel closed for %s", h.ExchangeName(), addr.Hex())
						return
					}
					s.processOneSwap(base, pair, addr, rawSwap, tradesChan, lock)

				case <-ctx.Done():
					log.Debugf("%s - shutting down stream for %s", h.ExchangeName(), addr.Hex())
					sub.Unsubscribe()
					return
				case err := <-sub.Err():
					log.Errorf("%s - subscription error for pool %s: %v", h.ExchangeName(), addr.Hex(), err)
					base.SubscribeChannel() <- addr
					return
				}

			case chan *PancakeswapV3Pair.Pancakev3pairSwap:
				select {
				case rawSwap, ok := <-ch:
					if !ok {
						log.Debugf("%s - swaps channel closed for %s", h.ExchangeName(), addr.Hex())
						return
					}
					s.processOneSwap(base, pair, addr, rawSwap, tradesChan, lock)

				case <-ctx.Done():
					log.Debugf("%s - shutting down stream for %s", h.ExchangeName(), addr.Hex())
					sub.Unsubscribe()
					return

				case err := <-sub.Err():
					log.Errorf("%s - subscription error for pool %s: %v", h.ExchangeName(), addr.Hex(), err)
					base.SubscribeChannel() <- addr
					return
				}

			default:
				log.Errorf("%s - unsupported swap channel type for %s", h.ExchangeName(), addr.Hex())
				sub.Unsubscribe()
				return
			}
		}
	}()
}

// 4) OnPoolRemoved: called after stopPool to clean up V3's poolMap.

func (h *uniswapV3Hooks) OnPoolRemoved(
	base *BaseDEXScraper,
	addr common.Address,
	lock *sync.RWMutex,
) {
	lock.Lock()
	delete(h.s.poolMap, addr)
	lock.Unlock()
	h.s.prices.remove(addr)
}

// 5) OnOrderChanged: called when pool.Order changed in the config diff.

func (h *uniswapV3Hooks) OnOrderChanged(
	base *BaseDEXScraper,
	addr common.Address,
	oldPool models.Pool,
	newPool models.Pool,
	branchMarketConfig string,
	lock *sync.RWMutex,
) {
	lock.Lock()
	defer lock.Unlock()

	pair, ok := h.s.poolMap[addr]
	if !ok {
		return
	}
	pair.Order = newPool.Order
	h.s.poolMap[addr] = pair
}

// Uniswap V3
func (s *UniswapV3Scraper) GetSwapsChannel(
	base *BaseDEXScraper,
	pairAddress common.Address,
) (chan *UniswapV3Pair.UniswapV3PairSwap, event.Subscription, error) {

	wsClient := base.WSClient()
	if wsClient == nil {
		return nil, nil, fmt.Errorf("WS client is nil for pair %s", pairAddress.Hex())
	}

	sink := make(chan *UniswapV3Pair.UniswapV3PairSwap)

	pairFiltererContract, err := UniswapV3Pair.NewUniswapV3PairFilterer(pairAddress, wsClient)
	if err != nil {
		return nil, nil, err
	}

	sub, err := pairFiltererContract.WatchSwap(
		&bind.WatchOpts{},
		sink,
		[]common.Address{},
		[]common.Address{},
	)
	if err != nil {
		log.Errorf("UniswapV3 - WatchSwap(%s) error: %v", pairAddress.Hex(), err)
		return nil, nil, err
	}

	return sink, sub, nil
}

// Pancakeswap V3
func (s *UniswapV3Scraper) GetPancakeSwapsChannel(
	base *BaseDEXScraper,
	pairAddress common.Address,
) (chan *PancakeswapV3Pair.Pancakev3pairSwap, event.Subscription, error) {

	wsClient := base.WSClient()
	if wsClient == nil {
		return nil, nil, fmt.Errorf("WS client is nil for pair %s", pairAddress.Hex())
	}

	sink := make(chan *PancakeswapV3Pair.Pancakev3pairSwap)

	pairFiltererContract, err := PancakeswapV3Pair.NewPancakev3pairFilterer(pairAddress, wsClient)
	if err != nil {
		return nil, nil, err
	}

	sub, err := pairFiltererContract.WatchSwap(
		&bind.WatchOpts{},
		sink,
		[]common.Address{},
		[]common.Address{},
	)
	if err != nil {
		log.Errorf("PancakeswapV3 - WatchSwap(%s) error: %v", pairAddress.Hex(), err)
		return nil, nil, err
	}

	return sink, sub, nil
}

// normalizeUniV3Swap takes a swap as returned by the swap contract's channel and converts it to a UniswapV3Swap type.
func (s *UniswapV3Scraper) normalizeUniV3Swap(swapI interface{}) (normalizedSwap UniswapV3Swap) {
	switch swap := swapI.(type) {
	case *UniswapV3Pair.UniswapV3PairSwap:
		pair := s.poolMap[swap.Raw.Address]
		amount0, _ := new(big.Float).Quo(new(big.Float).SetInt(swap.Amount0), pair.Divisor0).Float64()
		amount1, _ := new(big.Float).Quo(new(big.Float).SetInt(swap.Amount1), pair.Divisor1).Float64()
		normalizedSwap = UniswapV3Swap{
			ID:        swap.Raw.TxHash.Hex(),
			Timestamp: time.Now().Unix(),
			Pair:      pair,
			Amount0:   amount0,
			Amount1:   amount1,
		}
	case *PancakeswapV3Pair.Pancakev3pairSwap:
		pair := s.poolMap[swap.Raw.Address]
		amount0, _ := new(big.Float).Quo(new(big.Float).SetInt(swap.Amount0), pair.Divisor0).Float64()
		amount1, _ := new(big.Float).Quo(new(big.Float).SetInt(swap.Amount1), pair.Divisor1).Float64()
		normalizedSwap = UniswapV3Swap{
			ID:        swap.Raw.TxHash.Hex(),
			Timestamp: time.Now().Unix(),
			Pair:      pair,
			Amount0:   amount0,
			Amount1:   amount1,
		}
	}

	return
}

// rawSwapDataUniV3 extracts the raw amounts, the post-swap sqrtPriceX96 and the reorg flag
// from a V3 swap event.
func rawSwapDataUniV3(swapI interface{}) (amount0, amount1, sqrtPriceX96 *big.Int, removed bool) {
	switch swap := swapI.(type) {
	case *UniswapV3Pair.UniswapV3PairSwap:
		return swap.Amount0, swap.Amount1, swap.SqrtPriceX96, swap.Raw.Removed
	case *PancakeswapV3Pair.Pancakev3pairSwap:
		return swap.Amount0, swap.Amount1, swap.SqrtPriceX96, swap.Raw.Removed
	}
	return nil, nil, nil, false
}

func getSwapDataUniV3(swap UniswapV3Swap) (price float64, volume float64) {
	volume = swap.Amount0
	if swap.Amount0 == 0 {
		log.Warnf("Invalid swap data: Amount0=0 for tx %s", swap.ID)
		return 0, 0
	}
	price = math.Abs(swap.Amount1 / swap.Amount0)
	return
}

func makeTrade(
	pair UniV3Pair,
	price float64,
	volume float64,
	timestamp time.Time,
	address common.Address,
	foreignTradeID string,
	exchangeName string,
	blockchain string,
) models.Trade {
	token0 := pair.Token0
	token1 := pair.Token1
	return models.Trade{
		Price:          price,
		Volume:         volume,
		BaseToken:      token1,
		QuoteToken:     token0,
		Time:           timestamp,
		PoolAddress:    address.Hex(),
		ForeignTradeID: foreignTradeID,
		Exchange:       models.Exchange{Name: exchangeName, Blockchain: blockchain},
	}
}

func logTrade(t models.Trade) {
	log.Debugf(
		"Got trade at time %v - symbol: %s, pair: %s, price: %v, volume:%v",
		t.Time, t.QuoteToken.Symbol, t.QuoteToken.Symbol+"-"+t.BaseToken.Symbol, t.Price, t.Volume)
}

func (s *UniswapV3Scraper) GetAnySwapsChannel(
	base *BaseDEXScraper,
	pairAddress common.Address,
) (sink interface{}, sub event.Subscription, err error) {

	switch base.exchange.Name {
	case PANCAKESWAPV3_EXCHANGE:
		return s.GetPancakeSwapsChannel(base, pairAddress)
	default:
		return s.GetSwapsChannel(base, pairAddress)
	}
}

func (s *UniswapV3Scraper) processOneSwap(
	base *BaseDEXScraper,
	pair UniV3Pair,
	addr common.Address,
	rawSwap interface{},
	tradesChan chan models.Trade,
	lock *sync.RWMutex,
) {
	// Any event proves the subscription is alive, including swaps dropped below.
	base.UpdateLastTradeTime(addr, time.Now(), lock)

	amount0, amount1, sqrtPriceX96, removed := rawSwapDataUniV3(rawSwap)
	if removed {
		// Log reverted by a chain reorg. The tracker still holds the post-swap price of the
		// orphaned swap, so the next swap may be checked against a slightly wrong reference.
		return
	}

	// Record the post-swap price before any early return, so that it serves as the
	// pre-swap price of the next swap.
	prevSqrtPriceX96 := s.prices.swap(addr, sqrtPriceX96)

	minRawAmount, maxPriceDeviation := swapSanityConfig()
	if !hasRoundingPrecision(amount0, amount1, minRawAmount) {
		log.Debugf("%s - skip swap with rounding-distorted price (amount0=%v, amount1=%v), pool=%s",
			base.exchange.Name, amount0, amount1, addr.Hex())
		return
	}

	swap := s.normalizeUniV3Swap(rawSwap)

	price, volume := getSwapDataUniV3(swap)
	if math.IsNaN(price) || math.IsInf(price, 0) || price == 0 {
		log.Debugf("%s - skip zero/+inf price, tx=%s", base.exchange.Name, swap.ID)
		return
	}

	if prevSqrtPriceX96 != nil {
		prePrice := sqrtPriceX96ToPrice(prevSqrtPriceX96, pair.Token0.Decimals, pair.Token1.Decimals)
		if deviation, ok := checkPriceDeviation(price, prePrice, pair.Fee, maxPriceDeviation); !ok {
			log.Warnf("%s - skip swap deviating from pool price: price=%v, pre-swap pool price=%v, deviation=%.4f, fee=%v, pool=%s, tx=%s",
				base.exchange.Name, price, prePrice, deviation, pair.Fee, addr.Hex(), swap.ID)
			return
		}
	}

	t := makeTrade(
		pair,
		price,
		volume,
		time.Unix(swap.Timestamp, 0),
		addr,
		swap.ID,
		base.exchange.Name,
		base.exchange.Blockchain,
	)

	switch pair.Order {
	case 0:
		tradesChan <- t
	case 1:
		t.SwapTrade()
		tradesChan <- t
	case 2:
		logTrade(t)
		tradesChan <- t
		t.SwapTrade()
		tradesChan <- t
	}
	logTrade(t)
}
