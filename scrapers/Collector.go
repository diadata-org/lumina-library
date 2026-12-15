package scrapers

import (
	"context"
	"sync"
	"time"

	"github.com/diadata-org/lumina-library/metrics"
	models "github.com/diadata-org/lumina-library/models"
)

// Collector starts scrapers for all exchanges given by @exchangePairs.
func Collector(
	exchangePairs []models.ExchangePair,
	pools []models.Pool,
	tradesblockChannel chan map[string]models.TradesBlock,
	triggerChannel chan time.Time,
	failoverChannel chan string,
	branchMarketConfig string,
	wg *sync.WaitGroup,
) {

	// exchangepairMap maps a centralized exchange onto the given pairs.
	exchangepairMap := models.MakeExchangepairMap(exchangePairs)
	log.Debugf("Collector - exchangepairMap: %v.", exchangepairMap)
	// poolMap maps a decentralized exchange onto the given pools.
	poolMap := models.MakePoolMap(pools)
	log.Debugf("Collector - poolMap: %v.", poolMap)

	// Start all needed scrapers.
	// @tradesChannelIn collects trades from the started scrapers.
	tradesChannelIn := make(chan models.Trade)
	for exchange := range exchangepairMap {
		wg.Add(1)
		go RunScraper(context.Background(), exchange, exchangepairMap[exchange], []models.Pool{}, tradesChannelIn, failoverChannel, branchMarketConfig, wg)
	}
	for exchange := range poolMap {
		wg.Add(1)
		go RunScraper(context.Background(), exchange, []models.ExchangePair{}, poolMap[exchange], tradesChannelIn, failoverChannel, branchMarketConfig, wg)
	}

	// tradesblockMap maps an exchangpair identifier onto a TradesBlock.
	// This also means that each value in the map consists of trades of only one exchangepair.
	// We call these blocks "atomic" tradesblocks.
	// TO DO: Make a dedicated type for atomic tradesblocks?
	tradesblockMap := make(map[string]models.TradesBlock)
	var starttime time.Time

	// restartFailures counts consecutive failed config reads per exchange when restarting its
	// scraper. restartPending marks exchanges whose config read is in flight. Both are only
	// accessed by the goroutine below.
	restartFailures := make(map[string]int)
	restartPending := make(map[string]bool)
	// restartResults receives the config reads for scraper restarts. The reads run in their own
	// goroutines because they can take minutes (retries, timeouts, GitHub rate limits), and the
	// loop below must keep draining trades and serving triggers meanwhile.
	restartResults := make(chan restartResult)

	go func() {
		for {
			select {
			case trade := <-tradesChannelIn:
				// Initialize block's starttime
				if starttime.Equal(time.Time{}) {
					starttime = time.Now()
				}

				metrics.TradesTotal.WithLabelValues(
					trade.Exchange.Name + ":" + trade.QuoteToken.Symbol + "-" + trade.BaseToken.Symbol,
				).Inc()

				if trade.PoolAddress == "" {
					// Determine exchangepair and the corresponding identifier in order to assign the tradesBlockMap.
					exchangepair := models.Pair{QuoteToken: trade.QuoteToken, BaseToken: trade.BaseToken}
					exchangepairIdentifier := exchangepair.ExchangePairIdentifier(trade.Exchange.Name)
					if _, ok := tradesblockMap[exchangepairIdentifier]; !ok {
						tradesblockMap[exchangepairIdentifier] = models.TradesBlock{
							Trades: []models.Trade{trade},
							Pair:   exchangepair,
						}
					} else {
						tradesblock := tradesblockMap[exchangepairIdentifier]
						tradesblock.Trades = append(tradesblock.Trades, trade)
						tradesblockMap[exchangepairIdentifier] = tradesblock
					}
				} else {
					poolIdentifier := models.PoolPairIdentifier(trade.Exchange.Blockchain, trade.PoolAddress, trade.QuoteToken.Symbol, trade.BaseToken.Symbol)
					if _, ok := tradesblockMap[poolIdentifier]; !ok {
						tradesblockMap[poolIdentifier] = models.TradesBlock{
							Trades: []models.Trade{trade},
							Pool:   models.Pool{Address: trade.PoolAddress, Blockchain: models.Blockchain{Name: trade.Exchange.Blockchain}},
							Pair:   models.Pair{QuoteToken: trade.QuoteToken, BaseToken: trade.BaseToken},
						}
					} else {
						tradesblock := tradesblockMap[poolIdentifier]
						tradesblock.Trades = append(tradesblock.Trades, trade)
						tradesblockMap[poolIdentifier] = tradesblock
					}
				}

			case timestamp := <-triggerChannel:

				log.Debugf("Collector - triggered at %v.", timestamp)
				for id := range tradesblockMap {
					tb := tradesblockMap[id]
					tb.Atomic = true
					tb.StartTime = starttime
					tb.EndTime = timestamp
					tradesblockMap[id] = tb
				}

				// set starttime for next block.
				starttime = timestamp

				tradesblockChannel <- tradesblockMap
				log.Infof("Collector - number of tradesblocks at %v: %v.", time.Now(), len(tradesblockMap))

				// Make a new tradesblockMap for the next trigger period.
				tradesblockMap = make(map[string]models.TradesBlock)

			case exchange := <-failoverChannel:
				if restartPending[exchange] {
					log.Debugf("Collector - Restart of %s already in progress.", exchange)
					continue
				}
				restartPending[exchange] = true
				log.Debugf("Collector - Restart scraper for %s.", exchange)
				go func() {
					exchangePairs, err := readExchangePairs([]string{exchange}, branchMarketConfig)
					restartResults <- restartResult{exchange: exchange, exchangePairs: exchangePairs, err: err}
				}()

			case res := <-restartResults:
				delete(restartPending, res.exchange)
				if res.err != nil {
					// Don't restart with a missing or partial config, and don't stop the other
					// exchanges either: retry the restart later.
					restartFailures[res.exchange]++
					delay := failoverRetryDelay(restartFailures[res.exchange])
					log.Errorf("Collector - Read exchange pairs config for %s failed (%d in a row), retrying restart in %v: %v",
						res.exchange, restartFailures[res.exchange], delay, res.err)
					time.AfterFunc(delay, func() { failoverChannel <- res.exchange })
					continue
				}
				delete(restartFailures, res.exchange)
				wg.Add(1)
				newExchangepairMap := models.MakeExchangepairMap(res.exchangePairs)
				go RunScraper(
					context.Background(),
					res.exchange,
					newExchangepairMap[res.exchange],
					[]models.Pool{},
					tradesChannelIn,
					failoverChannel,
					branchMarketConfig,
					wg,
				)
			}
		}
	}()

	defer wg.Wait()
}

// readExchangePairs reads exchange pair configs. It is a variable so tests can stub it.
var readExchangePairs = models.ExchangePairsFromConfigFiles

// restartResult is the outcome of reading an exchange's config for a scraper restart.
type restartResult struct {
	exchange      string
	exchangePairs []models.ExchangePair
	err           error
}

// Retry delays for restarting a scraper whose config couldn't be read: they double with each
// consecutive failure, so that a long GitHub outage doesn't cause a request every few seconds.
const (
	failoverRetryDelayMin = 30 * time.Second
	failoverRetryDelayMax = 10 * time.Minute
)

// failoverRetryDelay returns the delay before the next restart attempt after the given number
// of consecutive failures.
func failoverRetryDelay(failures int) time.Duration {
	d := failoverRetryDelayMin
	for k := 1; k < failures && d < failoverRetryDelayMax; k++ {
		d *= 2
	}
	return min(d, failoverRetryDelayMax)
}
