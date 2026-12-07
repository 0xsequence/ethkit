package ethmonitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xsequence/ethkit/ethrpc"
	"github.com/0xsequence/ethkit/go-ethereum"
	"github.com/0xsequence/ethkit/go-ethereum/common"
	"github.com/0xsequence/ethkit/go-ethereum/core/types"
	"github.com/0xsequence/ethkit/util"
	"github.com/goware/breaker"
	memcache "github.com/goware/cachestore-mem"
	cachestore "github.com/goware/cachestore2"
	"github.com/goware/channel"
	"github.com/goware/superr"
	"github.com/zeebo/xxh3"
)

var DefaultOptions = Options{
	Logger:                           slog.New(slog.NewTextHandler(io.Discard, nil)), // no logger by default
	PollingInterval:                  1500 * time.Millisecond,
	StreamingErrorResetInterval:      2 * time.Minute,
	StreamingRetryAfter:              5 * time.Minute,
	StreamingErrNumToSwitchToPolling: 3,
	StreamHealthCheckInterval:        10 * time.Second,
	StreamHealthCheckStaleness:       60 * time.Second,
	StreamingDisabled:                false,
	UnsubscribeOnStop:                false,
	Timeout:                          20 * time.Second,
	StartBlockNumber:                 nil, // latest
	TrailNumBlocksBehindHead:         0,   // latest
	BlockRetentionLimit:              200,
	WithLogs:                         false,
	LogTopics:                        []common.Hash{}, // all logs
	DebugLogging:                     false,
	CacheExpiry:                      600 * time.Second,
	PrefetchConcurrency:              0, // Prefetching is disabled by default
	PrefetchWindow:                   0, // 4x PrefetchConcurrency set on init
	Alerter:                          util.NoopAlerter(),
	MaxLogsAttempts:                  10,
	StrictLogs:                       false, // publish unresolved blocks without logs once evicted
}

type Options struct {
	// Logger used by ethmonitor to log warnings and debug info
	Logger *slog.Logger

	// (optional) ChainID is the chainID to use for the monitor. We
	// also confirm it with the provider, but in case you're using a monitor
	// with a faulty node, this can be used to manually set the chainID.
	ChainID *big.Int

	// PollingInterval to query the chain for new blocks
	PollingInterval time.Duration

	// StreamingErrorResetInterval is the time to reset the streaming error count
	StreamingErrorResetInterval time.Duration

	// StreamingRetryAfter is the time to wait before retrying the streaming again
	StreamingRetryAfter time.Duration

	// StreamingErrNumToSwitchToPolling is the number of errors before switching to polling
	StreamingErrNumToSwitchToPolling int

	// StreamHealthCheckInterval is how often the streaming listener verifies
	// the last received head is still fresh. 0 disables the check.
	StreamHealthCheckInterval time.Duration

	// StreamHealthCheckStaleness is the max age of the head last received
	// from the stream. When the head exceeds it, the node's head is fetched
	// over http and the subscription is dropped only if the node is ahead
	// of the stream, so idle chains stay streaming. Set it well above the
	// chain's block time.
	StreamHealthCheckStaleness time.Duration

	// StreamingDisabled flag to force disable streaming even if the provider supports it
	StreamingDisabled bool

	// Auto-unsubscribe on monitor stop or error
	UnsubscribeOnStop bool

	// Timeout duration used by the rpc client when fetching data from the remote node.
	Timeout time.Duration

	// StartBlockNumber to begin the monitor from.
	StartBlockNumber *big.Int

	// Bootstrap flag which indicates the monitor will expect the monitor's
	// events to be bootstrapped, and will continue from that point. This also
	// takes precedence over StartBlockNumber when set to true.
	Bootstrap bool

	// TrailNumBlocksBehindHead is the number of blocks we trail behind
	// the head of the chain before broadcasting new events to the subscribers.
	TrailNumBlocksBehindHead int

	// BlockRetentionLimit is the number of blocks we keep on the canonical chain
	// cache.
	BlockRetentionLimit int

	// WithLogs will include logs with the blocks if specified true.
	WithLogs bool

	// LogTopics selects values for the first topic of each log. Empty filtered
	// results are accepted because a nonzero bloom does not prove a match.
	LogTopics []common.Hash

	// CacheBackend to use for caching block data
	// NOTE: do not use this unless you know what you're doing.
	// In most cases leave this nil.
	CacheBackend cachestore.Backend

	// CacheExpiry is how long to keep each record in cache
	CacheExpiry time.Duration

	// PrefetchConcurrency is the number of workers fetching blocks (and their
	// logs, when WithLogs is set) ahead of the monitor while it trails the chain
	// head. Prefetched payloads land in the cache, so the monitor's serial loop
	// reads them as cache hits instead of paying node round-trips per block.
	// Useful on chains whose block rate outpaces a serial fetch. If no
	// CacheBackend is set, an in-memory cache is used. 0 disables prefetching.
	// A prefetched block may be reorged out before it is read, producing an
	// Added then Removed event; subscribers must already handle such reorgs.
	PrefetchConcurrency int

	// PrefetchWindow is how many blocks past the monitor's next block the
	// prefetcher may fetch. Defaults to 4x PrefetchConcurrency.
	PrefetchWindow int

	// Alerter config via github.com/goware/alerter
	Alerter util.Alerter

	// MaxLogsAttempts is the number of failed eth_getLogs attempts for a block,
	// after which its logs are taken from its receipts. Defaults to 10.
	MaxLogsAttempts int

	// StrictLogs, when true, never publishes a block whose logs can't be
	// confirmed by eth_getLogs or its receipts. The monitor keeps retrying and
	// returns ErrFatal(ErrQueueFull) if the publish queue overflows, which was
	// the behaviour before this option existed. When false (the default), such
	// a block is published with empty logs once it leaves the chain cache
	// (BlockRetentionLimit), with an Error log and an alert.
	StrictLogs bool

	// DebugLogging toggle
	DebugLogging bool
}

var (
	ErrFatal                 = errors.New("ethmonitor: fatal error, stopping")
	ErrReorg                 = errors.New("ethmonitor: block reorg")
	ErrUnexpectedParentHash  = errors.New("ethmonitor: unexpected parent hash")
	ErrUnexpectedBlockNumber = errors.New("ethmonitor: unexpected block number")
	ErrQueueFull             = errors.New("ethmonitor: publish queue is full")
	ErrMaxAttempts           = errors.New("ethmonitor: max attempts hit")
	ErrMonitorStopped        = errors.New("ethmonitor: stopped")
)

type Monitor struct {
	options Options

	log      *slog.Logger
	alert    util.Alerter
	provider ethrpc.RawInterface

	chain             *Chain
	chainID           *big.Int
	nextBlockNumber   *big.Int
	nextBlockNumberMu sync.Mutex
	pollInterval      atomic.Int64
	isStreamingMode   atomic.Bool

	// hitStreak counts the run loop's consecutive fetches which found the
	// next block without a miss, capped to avoid overflow.
	hitStreak atomic.Int32

	// latestHead bounds prefetch scheduling using the most recent newHeads
	// event or, in polling mode, the prefetcher's head poll.
	latestHead atomic.Uint64

	// settledHeaders is set once a block header carrying settledHeight is seen.
	settledHeaders atomic.Bool

	// blockReceiptsUnsupported is set once the node answers eth_getBlockReceipts
	// with a method-not-found error, after which receiptLogs uses
	// per-transaction receipts.
	blockReceiptsUnsupported atomic.Bool

	cache    cachestore.Store[[]byte]
	prefetch *prefetcher

	publishCh    chan Blocks
	publishQueue *queue
	subscribers  []*subscriber

	ctx     context.Context
	ctxStop context.CancelFunc
	running int32
	mu      sync.RWMutex
}

func NewMonitor(provider ethrpc.RawInterface, options ...Options) (*Monitor, error) {
	opts := DefaultOptions
	if len(options) > 0 {
		opts = options[0]
	}

	if opts.Logger == nil {
		return nil, fmt.Errorf("ethmonitor: logger is nil")
	}
	if opts.Alerter == nil {
		opts.Alerter = util.NoopAlerter()
	}

	opts.BlockRetentionLimit += opts.TrailNumBlocksBehindHead
	if opts.BlockRetentionLimit < 2 {
		// minimum 2 blocks to track, as we need the previous
		// block to verify the current block
		opts.BlockRetentionLimit = 2
	}

	if opts.DebugLogging {
		// opts.Logger = // TODO: set the log level to Debug, however
		// with slog, we can't modify the log level after the logger is created.
	}

	if opts.MaxLogsAttempts <= 0 {
		opts.MaxLogsAttempts = 10
	}

	if opts.StreamHealthCheckInterval > 0 && opts.StreamHealthCheckStaleness <= opts.StreamHealthCheckInterval {
		return nil, fmt.Errorf("ethmonitor: StreamHealthCheckStaleness must be greater than StreamHealthCheckInterval")
	}

	if opts.PrefetchConcurrency < 0 {
		opts.PrefetchConcurrency = 0
	}
	if opts.PrefetchConcurrency > 0 && opts.PrefetchWindow <= 0 {
		opts.PrefetchWindow = 4 * opts.PrefetchConcurrency
	}

	// prefetching hands payloads to the monitor loop through the cache,
	// so it needs one even when the caller didn't configure a backend.
	if opts.PrefetchConcurrency > 0 && opts.CacheBackend == nil {
		// room for a block-by-number and a logs entry per block in the
		// window, plus headroom for by-hash lookups during reorgs.
		backend, err := memcache.NewBackend(uint32(4*opts.PrefetchWindow + 256))
		if err != nil {
			return nil, fmt.Errorf("ethmonitor: creating prefetch cache: %w", err)
		}
		opts.CacheBackend = backend
	}

	var cache cachestore.Store[[]byte]
	if opts.CacheBackend != nil {
		if opts.CacheExpiry == 0 {
			opts.CacheExpiry = 300 * time.Second
		}
		cache = cachestore.OpenStore[[]byte](opts.CacheBackend, cachestore.WithDefaultKeyExpiry(opts.CacheExpiry))
	}

	m := &Monitor{
		options:      opts,
		log:          opts.Logger,
		alert:        opts.Alerter,
		provider:     provider,
		chain:        newChain(opts.BlockRetentionLimit, opts.Bootstrap),
		chainID:      nil,
		cache:        cache,
		publishCh:    make(chan Blocks),
		publishQueue: newQueue(opts.BlockRetentionLimit * 2),
		subscribers:  make([]*subscriber, 0),
	}
	if opts.PrefetchConcurrency > 0 {
		m.prefetch = newPrefetcher(m, opts.PrefetchConcurrency, opts.PrefetchWindow)
	}
	return m, nil
}

func (m *Monitor) lazyInit(ctx context.Context) error {
	var err error
	m.chainID, err = getChainID(ctx, m.provider)
	if err != nil {
		// Allow monitor to use a manually set chainID if provided, in case
		// the provider is faulty.
		if m.options.ChainID != nil {
			m.chainID = m.options.ChainID
			m.log.Error(fmt.Sprintf("ethmonitor: using manually set chainID: %s due to error: %v", m.chainID.String(), err))
			return nil
		}
		return fmt.Errorf("ethmonitor: lazyInit failed to get chainID from provider: %w", err)
	}

	// Confirm the chainID passed to options matches the provider chainID
	if m.options.ChainID != nil && m.chainID.Cmp(m.options.ChainID) != 0 {
		return fmt.Errorf("ethmonitor: chainID passed to options %s does not match provider chainID %s", m.options.ChainID.String(), m.chainID.String())
	}

	return nil
}

func (m *Monitor) Run(ctx context.Context) error {
	if m.IsRunning() {
		return fmt.Errorf("ethmonitor: already running")
	}

	ctx, cancel := context.WithCancel(ctx)
	m.ctx, m.ctxStop = ctx, cancel

	atomic.StoreInt32(&m.running, 1)
	defer atomic.StoreInt32(&m.running, 0)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	m.hitStreak.Store(0)
	m.latestHead.Store(0)
	m.isStreamingMode.Store(false)

	if err := m.lazyInit(ctx); err != nil {
		return err
	}

	// Check if in bootstrap mode -- in which case we expect nextBlockNumber
	// to already be set.
	if m.options.Bootstrap && m.chain.blocks == nil {
		return errors.New("ethmonitor: monitor is in Bootstrap mode, and must be bootstrapped before run")
	}

	// Start from latest, or start from a specific block number
	if m.chain.Head() != nil {
		// starting from last block of our canonical chain
		m.nextBlockNumber = big.NewInt(0).Add(m.chain.Head().Number(), big.NewInt(1))
	} else if m.options.StartBlockNumber != nil {
		if m.options.StartBlockNumber.Cmp(big.NewInt(0)) >= 0 {
			// starting from specific block number
			m.nextBlockNumber = m.options.StartBlockNumber
		} else {
			// starting some number blocks behind the latest block num
			latestBlock, _ := m.provider.BlockByNumber(m.ctx, nil)
			if latestBlock != nil && latestBlock.Number() != nil {
				m.nextBlockNumber = big.NewInt(0).Add(latestBlock.Number(), m.options.StartBlockNumber)
				if m.nextBlockNumber.Cmp(big.NewInt(0)) < 0 {
					m.nextBlockNumber = nil
				}
			}
		}
	} else {
		// noop, starting from the latest block on the network
	}

	if m.nextBlockNumber == nil {
		m.log.Info("ethmonitor: starting from block=latest")
	} else {
		m.log.Info(fmt.Sprintf("ethmonitor: starting from block=%d", m.nextBlockNumber))
	}

	// Broadcast published events to all subscribers
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				m.log.Error(fmt.Sprintf("ethmonitor: panic in publish loop: %v - stack: %s", r, string(debug.Stack())))
				m.alert.Alert(context.Background(), "ethmonitor: panic in publish loop: %v", r)
			}
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case blocks := <-m.publishCh:
				if m.options.DebugLogging {
					m.log.Debug(fmt.Sprintf("ethmonitor: publishing block #%d, # events: %d", blocks.LatestBlock().NumberU64(), len(blocks)))
				}

				// broadcast to subscribers
				m.broadcast(blocks)
			}
		}
	}()

	// Monitor the chain for canonical representation
	err := m.monitor(ctx, &wg)
	if m.options.UnsubscribeOnStop {
		m.UnsubscribeAll(err)
	}
	return err
}

func (m *Monitor) Stop() {
	m.log.Info("ethmonitor: stop")
	if m.ctxStop != nil {
		m.ctxStop()
	}
	if m.options.UnsubscribeOnStop {
		m.UnsubscribeAll(ErrMonitorStopped)
	}
}

func (m *Monitor) IsRunning() bool {
	return atomic.LoadInt32(&m.running) == 1
}

func (m *Monitor) Options() Options {
	return m.options
}

func (m *Monitor) Provider() ethrpc.Interface {
	return m.provider
}

func (m *Monitor) IsStreamingEnabled() bool {
	return !m.options.StreamingDisabled && m.provider.IsStreamingEnabled()
}

func (m *Monitor) IsStreamingMode() bool {
	return m.isStreamingMode.Load()
}

// nextBlockNum returns the number of the next block the run loop will fetch,
// or false while the monitor has not settled on one yet.
func (m *Monitor) nextBlockNum() (uint64, bool) {
	m.nextBlockNumberMu.Lock()
	defer m.nextBlockNumberMu.Unlock()
	if m.nextBlockNumber == nil || !m.nextBlockNumber.IsUint64() {
		return 0, false
	}
	return m.nextBlockNumber.Uint64(), true
}

// isCatchingUp reports whether the run loop found its next block on at least
// its last two fetches in a row, ie. the chain has been ahead of it.
func (m *Monitor) isCatchingUp() bool {
	return m.hitStreak.Load() >= 2
}

// nodeHead fetches the node's latest head over http, used by the stream
// health check to tell an idle chain from a stalled subscription.
func (m *Monitor) nodeHead(ctx context.Context) (*types.Header, error) {
	hctx, cancel := context.WithTimeout(ctx, m.options.Timeout)
	defer cancel()
	return m.provider.HeaderByNumber(hctx, nil)
}

func (m *Monitor) listenNewHead(ctx context.Context, wg *sync.WaitGroup) <-chan uint64 {
	ch := make(chan uint64)

	// This stream-only head controls listener pacing and resets on reconnect.
	// In polling mode it stays zero so each iteration waits for a poll tick;
	// m.latestHead separately bounds prefetch scheduling in either mode.
	var latestHeadBlock atomic.Uint64
	nextBlock := make(chan uint64)

	// The streaming error count outlives a restart of the new head loop, so
	// a stream that keeps crashing the loop also ends up in polling mode.
	var streamingErrCount int
	var streamingErrLastTime time.Time

	// recordStreamingErr tracks the streaming error count. The count
	// resets when the previous error is older than the reset interval,
	// so sporadic reconnects spaced far apart never accumulate into a
	// switch to polling.
	recordStreamingErr := func() {
		if !streamingErrLastTime.IsZero() && time.Since(streamingErrLastTime) > m.options.StreamingErrorResetInterval {
			streamingErrCount = 0
		}
		streamingErrCount++
		streamingErrLastTime = time.Now()
	}

	wg.Add(2)
	var newHeadLoop func()
	newHeadLoop = func() {
		// sub is the live newHeads subscription, dropped if the loop panics
		var sub ethereum.Subscription

		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				m.log.Error(fmt.Sprintf("ethmonitor (chain %s): panic in new head loop: %v - stack: %s", m.chainID.String(), r, string(debug.Stack())))
				m.alert.Alert(context.Background(), "ethmonitor (chain %s): panic in new head loop: %v", m.chainID.String(), r)
				if sub != nil {
					sub.Unsubscribe()
				}

				// The next block loop waits on nextBlock, so a loop that
				// stays down freezes the monitor head until the process
				// restarts. Start it again instead, after a short pause so a
				// panic on every head can't spin.
				recordStreamingErr()
				select {
				case <-ctx.Done():
					close(nextBlock)
				case <-time.After(2 * time.Second):
					wg.Add(1)
					go newHeadLoop()
				}
			}
		}()

	reconnect:
		// reset the latest head block
		latestHeadBlock.Store(0)

		// TODO: maybe we should add to RawInterface() to "inform" / "notify" that the provider
		// is producing errors.. ie. for the Node or WS provider.. and so, we can tell the upstream
		// that the provider is behaving issues... ReportFault(err), ReportFaultWS(err)
		//
		// NOTE, finally, the node-gateway does a similar check already, but we could do it in
		// the monitor directly too.

		// listen for new heads either via streaming or polling
		if m.IsStreamingEnabled() && streamingErrCount < m.options.StreamingErrNumToSwitchToPolling {
			// Streaming mode if available, where we listen for new heads
			// and push the new block number to the nextBlock channel.
			m.log.Info("ethmonitor: starting stream head listener")
			m.isStreamingMode.Store(true)

			newHeads := make(chan *types.Header)
			var err error
			sub, err = m.provider.SubscribeNewHeads(ctx, newHeads)
			if err != nil {
				m.log.Warn(fmt.Sprintf("ethmonitor (chain %s): websocket connect failed: %v", m.chainID.String(), err))
				m.alert.Alert(context.Background(), "ethmonitor (chain %s): websocket connect failed: %v", m.chainID.String(), err)
				select {
				case <-ctx.Done():
					close(nextBlock)
					return
				case <-time.After(2 * time.Second):
				}
				recordStreamingErr()
				goto reconnect
			}

			// A subscription can silently serve stale heads: no error arrives
			// on sub.Err(), while the node's http api keeps advancing. A
			// stale head alone doesn't prove the stream is stalled — idle
			// chains produce no blocks — so the node's head is fetched over
			// http and the subscription dropped only if the node is ahead:
			// by number (missed heads) or by timestamp (stale head data).
			// A zero StreamHealthCheckInterval disables the check.
			var lastHeadTime atomic.Int64
			lastHeadTime.Store(time.Now().Unix())

			// lastNodeHead is the highest head the staleness probe has seen
			// from the node over http, seeded when the subscription starts so
			// an idle chain never trips the check on connect.
			var lastNodeHead uint64
			baselineSet := false
			if m.options.StreamHealthCheckInterval > 0 {
				if header, err := m.nodeHead(ctx); err == nil {
					lastNodeHead = header.Number.Uint64()
					baselineSet = true
				}
			}

			var streamHealthCheck *time.Ticker
			var streamHealthCheckC <-chan time.Time
			if m.options.StreamHealthCheckInterval > 0 {
				streamHealthCheck = time.NewTicker(m.options.StreamHealthCheckInterval)
				streamHealthCheckC = streamHealthCheck.C
			}

			// processHead reports false for a head without a block number:
			// a "null" newHeads notification decodes to a nil header with no
			// error, and the stream is not trusted after sending one.
			processHead := func(newHead *types.Header) bool {
				if newHead == nil || newHead.Number == nil {
					return false
				}
				latestHeadBlock.Store(newHead.Number.Uint64())
				m.latestHead.Store(newHead.Number.Uint64())
				lastHeadTime.Store(int64(newHead.Time))
				if m.prefetch != nil {
					m.prefetch.notify()
				}
				select {
				case nextBlock <- newHead.Number.Uint64():
				default:
					// non-blocking
				}
				return true
			}

			// drainNewHeads processes every head waiting on the channel,
			// reporting false if one of them is invalid.
			drainNewHeads := func() bool {
				for {
					select {
					case newHead := <-newHeads:
						if !processHead(newHead) {
							return false
						}
					default:
						return true
					}
				}
			}

			for {
				select {
				case <-ctx.Done():
					// if we're done, we'll unsubscribe and close the nextBlock channel
					if streamHealthCheck != nil {
						streamHealthCheck.Stop()
					}
					sub.Unsubscribe()
					close(nextBlock)
					return

				case err := <-sub.Err():
					// if we have an error, we'll reconnect
					m.log.Warn(fmt.Sprintf("ethmonitor (chain %s): websocket subscription closed, error: %v", m.chainID.String(), err))
					m.alert.Alert(context.Background(), "ethmonitor (chain %s): websocket subscription closed, error: %v", m.chainID.String(), err)
					sub.Unsubscribe()
					if streamHealthCheck != nil {
						streamHealthCheck.Stop()
					}

					recordStreamingErr()
					goto reconnect

				case newHead := <-newHeads:
					if !processHead(newHead) {
						m.log.Warn(fmt.Sprintf("ethmonitor (chain %s): newHeads stream sent an invalid head, reconnecting", m.chainID.String()))
						m.alert.Alert(context.Background(), "ethmonitor (chain %s): newHeads stream sent an invalid head, reconnecting", m.chainID.String())
						sub.Unsubscribe()
						if streamHealthCheck != nil {
							streamHealthCheck.Stop()
						}

						recordStreamingErr()
						goto reconnect
					}

				case <-streamHealthCheckC:
					last := lastHeadTime.Load()
					if last == 0 || time.Since(time.Unix(last, 0)) <= m.options.StreamHealthCheckStaleness {
						continue
					}
					header, err := m.nodeHead(ctx)
					if err != nil {
						// the node is unreachable over http too; keep the
						// subscription and retry on the next tick
						m.log.Warn(fmt.Sprintf("ethmonitor (chain %s): stream health check failed to fetch the node head: %v", m.chainID.String(), err))
						continue
					}
					// heads delivered while the probe was in flight are
					// parked on newHeads, invisible to the comparison below:
					// process them first so a healthy stream is not dropped
					// over a head it already received but has not read yet
					if !drainNewHeads() {
						m.log.Warn(fmt.Sprintf("ethmonitor (chain %s): newHeads stream sent an invalid head, reconnecting", m.chainID.String()))
						m.alert.Alert(context.Background(), "ethmonitor (chain %s): newHeads stream sent an invalid head, reconnecting", m.chainID.String())
						sub.Unsubscribe()
						streamHealthCheck.Stop()

						recordStreamingErr()
						goto reconnect
					}
					last = lastHeadTime.Load()
					if last == 0 || time.Since(time.Unix(last, 0)) <= m.options.StreamHealthCheckStaleness {
						continue
					}
					nodeNum := header.Number.Uint64()
					streamHead := latestHeadBlock.Load()
					if !baselineSet && streamHead == 0 {
						// the connect-time probe failed: this observation
						// establishes the baseline rather than proving
						// the node advanced since connect
						lastNodeHead = nodeNum
						baselineSet = true
						continue
					}
					// the baseline only guards before the first streamed
					// head, so a chain idle from connect stays quiet;
					// afterwards the node being past the streamed head is
					// a confirmed gap no matter when it opened
					stalled := nodeNum > streamHead && (streamHead > 0 || nodeNum > lastNodeHead)
					if !stalled {
						// the node is at the stream's head: the chain is idle
						// unless the node's head carries a newer chain
						// timestamp than the head the stream delivered, ie
						// the stream serves stale data
						stalled = header.Time > uint64(last)
					}
					if !stalled {
						lastNodeHead = nodeNum
						continue
					}
					age := time.Since(time.Unix(last, 0)).Round(time.Second)
					m.log.Warn(fmt.Sprintf("ethmonitor (chain %s): newHeads stream stalled, last head block %d is %s old, reconnecting", m.chainID.String(), latestHeadBlock.Load(), age))
					m.alert.Alert(context.Background(), "ethmonitor (chain %s): newHeads stream stalled, last head block %d is %s old, reconnecting", m.chainID.String(), latestHeadBlock.Load(), age)
					sub.Unsubscribe()
					streamHealthCheck.Stop()

					recordStreamingErr()
					goto reconnect
				}
			}
		} else {
			// We default to polling if streaming is not enabled
			m.log.Info("ethmonitor: starting poll head listener")
			m.isStreamingMode.Store(false)

			retryStreamingTimer := time.NewTimer(m.options.StreamingRetryAfter)
			for {
				// if streaming is enabled, we'll retry streaming
				if m.IsStreamingEnabled() {
					select {
					case <-retryStreamingTimer.C:
						// retry streaming
						m.log.Info("ethmonitor: retrying streaming...")
						streamingErrCount = 0
						retryStreamingTimer.Stop()
						goto reconnect
					default:
						// non-blocking
					}
				}

				// Polling mode, where we poll for the latest block number
				select {
				case <-ctx.Done():
					// if we're done, we'll close the nextBlock channel
					close(nextBlock)
					retryStreamingTimer.Stop()
					return

				case <-time.After(time.Duration(m.pollInterval.Load())):
					select {
					case nextBlock <- 0:
					case <-ctx.Done():
					}
				}
			}
		}
	}
	go newHeadLoop()

	// The main loop which notifies the monitor to continue to the next block
	go func() {
		defer wg.Done()
		defer func() {
			if r := recover(); r != nil {
				m.log.Error(fmt.Sprintf("ethmonitor: panic in next block loop: %v - stack: %s", r, string(debug.Stack())))
				m.alert.Alert(context.Background(), "ethmonitor: panic in next block loop: %v", r)
			}
		}()

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			var nextBlockNumber uint64
			m.nextBlockNumberMu.Lock()
			if m.nextBlockNumber != nil {
				nextBlockNumber = m.nextBlockNumber.Uint64()
			}
			m.nextBlockNumberMu.Unlock()

			latestBlockNum := latestHeadBlock.Load()
			if nextBlockNumber == 0 || latestBlockNum > nextBlockNumber {
				// monitor is behind, so we just push to keep going without
				// waiting on the nextBlock channel
				select {
				case ch <- nextBlockNumber:
				case <-ctx.Done():
					return
				}
				continue
			} else {
				// wait for the next block
				select {
				case _, ok := <-nextBlock:
					if !ok {
						return
					}
				case <-ctx.Done():
					return
				}
				select {
				case ch <- latestBlockNum:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return ch
}

func (m *Monitor) monitor(ctx context.Context, wg *sync.WaitGroup) error {
	events := Blocks{}

	// minLoopInterval is time we monitor between cycles. It's a fast
	// and fixed amount of time, as the internal method `fetchNextBlock`
	// will actually use the poll interval while searching for the next block.
	minLoopInterval := 5 * time.Millisecond

	// listen for new heads either via streaming or polling
	listenNewHead := m.listenNewHead(ctx, wg)

	// fetch blocks ahead of the run loop into the cache while we trail the head
	if m.prefetch != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.prefetch.run(ctx)
		}()
	}

	// monitor run loop
	for {
		select {

		case <-ctx.Done():
			return nil

		case newHeadNum := <-listenNewHead:
			// ensure we have a new head number
			m.nextBlockNumberMu.Lock()
			if m.nextBlockNumber != nil && newHeadNum > 0 && m.nextBlockNumber.Uint64() > newHeadNum {
				m.nextBlockNumberMu.Unlock()
				continue
			}
			m.nextBlockNumberMu.Unlock()

			// check if we have a head block, if not, then we set the nextBlockNumber
			headBlock := m.chain.Head()
			if headBlock != nil {
				m.nextBlockNumberMu.Lock()
				m.nextBlockNumber = big.NewInt(0).Add(headBlock.Number(), big.NewInt(1))
				m.nextBlockNumberMu.Unlock()
			}

			// fetch the next block, either via the stream or via a poll
			nextBlock, nextBlockPayload, miss, err := m.fetchNextBlock(ctx, false)

			// A cached block may be a stale entry from an abandoned fork, written by
			// this or a peer monitor even when local prefetching is disabled. Confirm
			// a parent mismatch with the node before treating it as a reorg.
			if err == nil && m.cache != nil && headBlock != nil && nextBlock.ParentHash() != headBlock.Hash() {
				nextBlock, nextBlockPayload, miss, err = m.refetchNextBlock(ctx, nextBlock)
			}

			if err != nil {
				m.hitStreak.Store(0)
				if errors.Is(err, context.DeadlineExceeded) {
					m.log.Info(fmt.Sprintf("ethmonitor: fetchNextBlock timed out: '%v', for blockNum:%v, retrying..", err, m.nextBlockNumber))
				} else {
					m.log.Info(fmt.Sprintf("ethmonitor: fetchNextBlock error reported '%v', for blockNum:%v, retrying..", err, m.nextBlockNumber))
				}

				// pause, then retry
				time.Sleep(m.options.PollingInterval)
				continue
			}

			// if we hit a miss between calls, then we reset the pollInterval, otherwise
			// we speed up the polling interval
			if miss {
				m.pollInterval.Store(int64(m.options.PollingInterval))
				m.hitStreak.Store(0)
			} else {
				m.pollInterval.Store(int64(clampDuration(minLoopInterval, time.Duration(m.pollInterval.Load())/4)))
				if m.hitStreak.Load() < 1<<20 {
					m.hitStreak.Add(1)
				}
			}

			// build deterministic set of add/remove events which construct the canonical chain
			events, err = m.buildCanonicalChain(ctx, nextBlock, nextBlockPayload, events)
			if err != nil {
				m.log.Warn(fmt.Sprintf("ethmonitor: error reported '%v', failed to build chain for next blockNum:%d blockHash:%s, retrying..",
					err, nextBlock.NumberU64(), nextBlock.Hash().Hex()))

				// pause, then retry
				time.Sleep(m.options.PollingInterval)
				continue
			}

			m.chain.mu.Lock()
			if m.options.WithLogs {
				m.addLogs(ctx, events)
				m.backfillChainLogs(ctx, events)
				m.resolveEvictedBlocks(ctx)
			} else {
				for _, b := range events {
					b.Logs = nil // nil it out to be clear to subscribers
					b.OK = true
				}
			}
			m.chain.mu.Unlock()

			// publish events
			err = m.publish(ctx, events)
			if err != nil {
				// failing to publish is considered a rare, but fatal error.
				// the only time this happens is if we fail to push an event to the publish queue.
				return superr.New(ErrFatal, err)
			}

			// clear events sink
			events = Blocks{}

			// the monitor advanced, which opens up room in the prefetch window
			if m.prefetch != nil {
				m.prefetch.notify()
			}
		}
	}
}

func (m *Monitor) buildCanonicalChain(ctx context.Context, nextBlock *types.Block, nextBlockPayload []byte, events Blocks) (Blocks, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	headBlock := m.chain.Head()

	if m.options.DebugLogging {
		m.log.Debug(fmt.Sprintf("ethmonitor: new block #%d hash:%s prevHash:%s numTxns:%d",
			nextBlock.NumberU64(), nextBlock.Hash().String(), nextBlock.ParentHash().String(), len(nextBlock.Transactions())))
	}

	if headBlock == nil || nextBlock.ParentHash() == headBlock.Hash() {
		// block-chaining it up
		block, err := m.chain.push(&Block{Event: Added, Block: nextBlock})
		if err != nil {
			return events, err
		}
		return append(events, block), nil
	}

	// next block doest match prevHash, therefore we must pop our previous block and recursively
	// rebuild the canonical chain
	poppedBlock := *m.chain.pop() // assign by value so it won't be mutated later
	poppedBlock.Event = Removed
	poppedBlock.OK = true // removed blocks are ready

	// purge the block num from the cache
	if m.cache != nil {
		key := CacheKeyBlockByNumber(m.chainID, poppedBlock.Number())
		err := m.cache.Delete(ctx, key)
		if err != nil {
			m.log.Warn(fmt.Sprintf("ethmonitor: error deleting block cache for block num %d due to: '%v'", err, poppedBlock.Number().Uint64()))
		}
	}

	// blocks prefetched above the popped block may be from the abandoned fork
	if m.prefetch != nil {
		m.prefetch.reset(ctx, poppedBlock.NumberU64())
	}

	if m.options.DebugLogging {
		m.log.Debug(fmt.Sprintf("ethmonitor: block reorg, reverting block #%d hash:%s prevHash:%s", poppedBlock.NumberU64(), poppedBlock.Hash().Hex(), poppedBlock.ParentHash().Hex()))
	}
	events = append(events, &poppedBlock)

	// let's always take a pause between any reorg for the polling interval time
	// to allow nodes to sync to the correct chain
	pause := max(2*m.options.PollingInterval, 2*time.Second)
	time.Sleep(pause)

	// Fetch/connect the broken chain backwards by traversing recursively via parent hashes
	nextParentBlock, nextParentBlockPayload, err := m.fetchBlockByHash(ctx, nextBlock.ParentHash())
	if err != nil {
		// NOTE: this is okay, it will auto-retry
		return events, err
	}

	events, err = m.buildCanonicalChain(ctx, nextParentBlock, nextParentBlockPayload, events)
	if err != nil {
		// NOTE: this is okay, it will auto-retry
		return events, err
	}

	block, err := m.chain.push(&Block{Event: Added, Block: nextBlock})
	if err != nil {
		return events, err
	}
	events = append(events, block)

	return events, nil
}

func (m *Monitor) addLogs(ctx context.Context, blocks Blocks) {
	tctx, cancel := context.WithTimeout(ctx, m.options.Timeout)
	defer cancel()

	for _, block := range blocks {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// skip, we already have logs for this block or its a removed block
		if block.OK {
			continue
		}

		// do not attempt to get logs for re-org'd blocks as the data
		// will be inconsistent and may never be available.
		if block.Event == Removed {
			block.OK = true
			continue
		}

		blockHash := block.Hash()

		logs, _, err := m.filterLogs(tctx, block.Block, m.logTopics())

		if err == nil {
			// filterLogs validates emptiness against the bloom, or against
			// receipts on settled-header chains, and the query topics.
			block.Logs = logs
			block.OK = true
			continue
		}

		// After MaxLogsAttempts failed fetches, take the logs from the block's
		// receipts instead, which are authoritative. Skip it when filterLogs
		// already failed on receipts in this attempt.
		block.logsAttempts++
		if block.logsAttempts >= m.options.MaxLogsAttempts && !errors.Is(err, errReceiptsFailed) {
			rerr := m.resolveFromReceipts(tctx, block)
			if rerr == nil {
				continue
			}
			err = fmt.Errorf("%w (receipts: %v)", err, rerr)
		}

		// mark for backfilling
		block.Logs = nil
		block.OK = false

		// NOTE: we do not error here as these logs will be backfilled before they are published anyways,
		// but we log the error anyways.
		m.log.Info(fmt.Sprintf("ethmonitor: [getLogs failed -- marking block %s for log backfilling] %v", blockHash.Hex(), err))
	}
}

// logTopics returns the topic filter for block log queries, which is also
// part of the logs cache key.
func (m *Monitor) logTopics() [][]common.Hash {
	topics := [][]common.Hash{}
	if len(m.options.LogTopics) > 0 {
		topics = append(topics, m.options.LogTopics)
	}
	return topics
}

func (m *Monitor) filterLogs(ctx context.Context, block *types.Block, topics [][]common.Hash) ([]types.Log, []byte, error) {
	var fetchedLogs []types.Log
	blockHash := block.Hash()
	// The block bloom covers all logs, so unrelated topics may set it even
	// when a topic-filtered query correctly returns no logs. Settled headers
	// carry the bloom of other blocks, so it says nothing about this block.
	settled := m.usesSettledHeaders()
	expectLogs := len(topics) == 0 && !settled && block.Bloom() != (types.Bloom{})

	getter := func(ctx context.Context, _ string) ([]byte, error) {
		if m.options.DebugLogging {
			m.log.Debug(fmt.Sprintf("ethmonitor: filterLogs is calling origin for block hash %s", blockHash))
		}

		tctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()

		logsPayload, err := m.provider.RawFilterLogs(tctx, ethereum.FilterQuery{
			BlockHash: &blockHash,
			Topics:    topics,
		})
		if err != nil {
			return nil, err
		}
		// Validate before caching so a malformed response cannot block log
		// backfilling until cache expiry.
		logs, err := m.unmarshalLogs(logsPayload, expectLogs)
		if err != nil {
			return nil, err
		}

		// On settled-header chains eth_getLogs does not wait for execution, so
		// an empty result may be premature. Receipt calls do wait, so confirm
		// it against them before it can be cached.
		if settled && len(topics) == 0 && len(logs) == 0 {
			receiptLogs, receiptsPayload, err := m.confirmEmptyLogs(ctx, block)
			if err != nil {
				return nil, err
			}
			if receiptsPayload != nil {
				logs, logsPayload = receiptLogs, receiptsPayload
			}
		}

		fetchedLogs = logs
		return logsPayload, nil
	}

	if m.cache == nil {
		resp, err := getter(ctx, "")
		if err != nil {
			return nil, resp, err
		}
		return fetchedLogs, resp, nil
	}

	key := CacheKeyBlockLogs(m.chainID, blockHash, topics)
	resp, err := m.cache.GetOrSetWithLockEx(ctx, key, getter, m.options.CacheExpiry)
	if err != nil {
		if ctx.Err() != nil {
			return nil, resp, ctx.Err()
		}
		// Keep logs available when the cache fails, just as for block fetches.
		// The direct result deliberately bypasses cache reads and writes.
		resp, err = getter(ctx, "")
		if err != nil {
			return nil, resp, err
		}
	}
	if fetchedLogs != nil {
		return fetchedLogs, resp, nil
	}
	logs, err := m.unmarshalLogs(resp, expectLogs)
	if err != nil {
		// Recover entries cached by peers or older monitors that did not
		// validate logs before writing them.
		if deleteErr := m.cache.Delete(ctx, key); deleteErr != nil {
			m.log.Warn(fmt.Sprintf("ethmonitor: error deleting invalid logs cache for block hash %s due to: '%v'", blockHash.Hex(), deleteErr))
		}
		return logs, resp, err
	}

	// Peers or older monitors may have cached a premature empty result for a
	// settled-header block without checking it against receipts.
	if settled && len(topics) == 0 && len(logs) == 0 {
		receiptLogs, receiptsPayload, err := m.confirmEmptyLogs(ctx, block)
		if err != nil {
			return nil, resp, err
		}
		if receiptsPayload != nil {
			if err := m.cache.SetEx(ctx, key, receiptsPayload, m.options.CacheExpiry); err != nil {
				m.log.Warn(fmt.Sprintf("ethmonitor: error replacing logs cache for block hash %s due to: '%v'", blockHash.Hex(), err))
			}
			return receiptLogs, receiptsPayload, nil
		}
	}
	return logs, resp, nil
}

// confirmEmptyLogs checks an empty eth_getLogs result for a settled-header
// block against the block's receipts. It returns the receipt logs and their
// payload when the receipts have logs, and a nil payload when they confirm
// the block has none.
func (m *Monitor) confirmEmptyLogs(ctx context.Context, block *types.Block) ([]types.Log, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	logs, err := m.receiptLogs(ctx, block)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errReceiptsFailed, err)
	}
	if len(logs) == 0 {
		if m.options.DebugLogging {
			m.log.Debug(fmt.Sprintf("ethmonitor: settled block %s: empty logs confirmed via receipts", block.Hash().Hex()))
		}
		return logs, nil, nil
	}
	m.log.Warn(fmt.Sprintf("ethmonitor: settled block %d %s: eth_getLogs returned no logs but receipts have %d, using receipt logs", block.NumberU64(), block.Hash().Hex(), len(logs)))
	payload, err := json.Marshal(logs)
	if err != nil {
		return nil, nil, err
	}
	return logs, payload, nil
}

func (m *Monitor) backfillChainLogs(ctx context.Context, newBlocks Blocks) {
	// Backfill logs for failed getLog calls across the retained chain.

	// In cases of re-orgs and inconsistencies with node state, in certain cases
	// we have to backfill log fetching and send an updated block event to subscribers.

	// We start by looking through our entire blocks retention for addLogs failed
	// and attempt to fetch the logs again for the same block object.
	//
	// NOTE: we only back-fill 'Added' blocks, as any 'Removed' blocks could be reverted
	// and their logs will never be available from a node.
	blocks := m.chain.blocks

	for i := len(blocks) - 1; i >= 0; i-- {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// check if this was a recently added block in the same cycle to avoid
		// making extra backfill calls which just happened before call to backfillChainLogs(..)
		if len(newBlocks) > 0 {
			_, ok := newBlocks.FindBlock(blocks[i].Hash())
			if ok {
				continue
			}
		}

		// attempt to backfill if necessary
		if !blocks[i].OK {
			m.addLogs(ctx, Blocks{blocks[i]})
			if blocks[i].Event == Added && blocks[i].OK {
				m.log.Info(fmt.Sprintf("ethmonitor: [getLogs backfill successful for block:%d %s]", blocks[i].NumberU64(), blocks[i].Hash().Hex()))
			}
		}
	}
}

func (m *Monitor) fetchNextBlock(ctx context.Context, bypassCache bool) (*types.Block, []byte, bool, error) {
	miss := false
	var fetchedBlock *types.Block

	var nextBlockNumber *big.Int
	m.nextBlockNumberMu.Lock()
	if m.nextBlockNumber != nil {
		nextBlockNumber = big.NewInt(0).Set(m.nextBlockNumber)
	}
	m.nextBlockNumberMu.Unlock()

	getter := func(ctx context.Context, _ string) ([]byte, error) {
		if m.options.DebugLogging {
			m.log.Debug(fmt.Sprintf("ethmonitor: fetchNextBlock is calling origin for number %s", nextBlockNumber))
		}
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
			}

			nextBlockPayload, err := m.fetchRawBlockByNumber(ctx, nextBlockNumber)
			if err != nil {
				m.log.Debug(fmt.Sprintf("ethmonitor: [retrying] failed to fetch next block # %d, due to: %v", nextBlockNumber, err))
				miss = true
				m.hitStreak.Store(0)
				if m.IsStreamingMode() {
					// in streaming mode, we'll use a shorter time to pause before we refetch
					time.Sleep(200 * time.Millisecond)
				} else {
					time.Sleep(m.options.PollingInterval)
				}
				continue
			}

			// Validate before caching so a bad node response cannot poison this
			// block number until cache expiry. Let the run loop retry decode errors.
			fetchedBlock, err = m.unmarshalBlock(nextBlockPayload)
			if err != nil {
				return nil, err
			}
			return nextBlockPayload, nil
		}
	}

	// Reorg confirmation must bypass cache reads and any in-flight cache getter.
	if bypassCache || m.cache == nil || nextBlockNumber == nil {
		resp, err := getter(ctx, "")
		if err != nil {
			return nil, resp, miss, err
		}
		return fetchedBlock, resp, miss, nil
	}

	// fetch with distributed mutex
	key := CacheKeyBlockByNumber(m.chainID, nextBlockNumber)
	resp, err := m.cache.GetOrSetWithLockEx(ctx, key, getter, m.options.CacheExpiry)
	if err != nil {
		if ctx.Err() != nil {
			return nil, resp, miss, ctx.Err()
		}
		// A cache timeout or a shared prefetch error must not interrupt the
		// serial fetch. Retry directly with the caller's context, preserving
		// the normal wait for a block that the node does not serve yet.
		// Deliberately bypass cache writes too; only origin misses slow polling.
		m.hitStreak.Store(0)
		resp, err = getter(ctx, "")
		if err != nil {
			return nil, resp, miss, err
		}
	}
	if fetchedBlock != nil {
		return fetchedBlock, resp, miss, nil
	}
	block, err := m.unmarshalBlock(resp)
	if err != nil {
		// A peer or an older monitor may have cached an invalid payload.
		if deleteErr := m.cache.Delete(ctx, key); deleteErr != nil {
			m.log.Warn(fmt.Sprintf("ethmonitor: error deleting invalid block cache for block num %s due to: '%v'", nextBlockNumber, deleteErr))
		}
	}
	return block, resp, miss, err
}

// refetchNextBlock drops the cached by-number entry for block and confirms the
// next block directly with the node, even if a peer repopulates the cache.
func (m *Monitor) refetchNextBlock(ctx context.Context, block *types.Block) (*types.Block, []byte, bool, error) {
	key := CacheKeyBlockByNumber(m.chainID, block.Number())
	if err := m.cache.Delete(ctx, key); err != nil {
		m.log.Warn(fmt.Sprintf("ethmonitor: error deleting block cache for block num %d due to: '%v'", block.NumberU64(), err))
	}
	if m.options.DebugLogging {
		m.log.Debug(fmt.Sprintf("ethmonitor: block #%d hash:%s does not extend head, refetching from origin", block.NumberU64(), block.Hash().Hex()))
	}
	return m.fetchNextBlock(ctx, true)
}

func CacheKeyBlockByNumber(chainID *big.Int, num *big.Int) string {
	return fmt.Sprintf("ethmonitor:%s:BlockNum:%s", chainID.String(), num.String())
}

func CacheKeyBlockByHash(chainID *big.Int, hash common.Hash) string {
	return fmt.Sprintf("ethmonitor:%s:BlockHash:%s", chainID.String(), hash.String())
}

func CacheKeyBlockLogs(chainID *big.Int, blockHash common.Hash, topics [][]common.Hash) string {
	topicsSubkey := uint64(0)
	if len(topics) > 0 {
		topicsDigest := xxh3.New()
		for _, hashes := range topics {
			for _, hash := range hashes {
				topicsDigest.Write(hash.Bytes())
			}
			topicsDigest.Write([]byte{'\n'})
		}
		topicsSubkey = topicsDigest.Sum64()
	}
	return fmt.Sprintf("ethmonitor:%s:Logs:hash=%s;topics=%d", chainID.String(), blockHash.String(), topicsSubkey)
}

func (m *Monitor) fetchRawBlockByNumber(ctx context.Context, num *big.Int) ([]byte, error) {
	if m.options.DebugLogging {
		m.log.Debug(fmt.Sprintf("ethmonitor: fetchRawBlockByNumber is calling origin for number %s", num))
	}
	maxErrAttempts, errAttempts := 3, 0 // quick retry in case of short-term node connection failures

	var blockPayload []byte
	var err error

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		if errAttempts >= maxErrAttempts {
			m.log.Info(fmt.Sprintf("ethmonitor: fetchBlockByNumber hit maxErrAttempts after %d tries for block num %v due to %v", errAttempts, num, err))
			return nil, superr.New(ErrMaxAttempts, err)
		}

		tctx, cancel := context.WithTimeout(ctx, m.options.Timeout)
		blockPayload, err = m.provider.RawBlockByNumber(tctx, num)
		cancel()

		if err != nil {
			// Clear the catch-up signal before retries, which may wait at the head.
			m.hitStreak.Store(0)
			if errors.Is(err, ethereum.NotFound) {
				return nil, ethereum.NotFound
			} else {
				m.log.Info(fmt.Sprintf("ethmonitor: fetchBlockByNumber failed due to: %v", err))
				errAttempts++
				time.Sleep(time.Duration(errAttempts) * time.Second)
				continue
			}
		}
		return blockPayload, nil
	}
}

func (m *Monitor) fetchBlockByHash(ctx context.Context, hash common.Hash) (*types.Block, []byte, error) {
	getter := func(ctx context.Context, _ string) ([]byte, error) {
		if m.options.DebugLogging {
			m.log.Debug(fmt.Sprintf("ethmonitor: fetchBlockByHash is calling origin for hash %s", hash))
		}
		maxNotFoundAttempts, notFoundAttempts := 2, 0 // waiting for node to sync
		maxErrAttempts, errAttempts := 2, 0           // quick retry in case of short-term node connection failures

		var blockPayload []byte
		var err error

		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
			}

			if notFoundAttempts >= maxNotFoundAttempts {
				return nil, ethereum.NotFound
			}
			if errAttempts >= maxErrAttempts {
				m.log.Warn(fmt.Sprintf("ethmonitor: fetchBlockByHash hit maxErrAttempts after %d tries for block hash %s due to %v", errAttempts, hash.Hex(), err))
				return nil, superr.New(ErrMaxAttempts, err)
			}

			tctx, cancel := context.WithTimeout(ctx, m.options.Timeout)
			blockPayload, err = m.provider.RawBlockByHash(tctx, hash)
			cancel()

			if err != nil {
				if errors.Is(err, ethereum.NotFound) {
					notFoundAttempts++
					time.Sleep(time.Duration(notFoundAttempts) * time.Second)
					continue
				} else {
					m.log.Info(fmt.Sprintf("ethmonitor: fetchBlockByHash attempt failed for hash %s due to: %v", hash.Hex(), err))
					errAttempts++
					time.Sleep(time.Duration(errAttempts) * time.Second)
					continue
				}
			}
			if len(blockPayload) > 0 {
				return blockPayload, nil
			} else {
				// Handle case where RawBlockByHash returns nil, nil (should ideally not happen)
				m.log.Warn(fmt.Sprintf("ethmonitor: fetchBlockByHash received empty payload without error for hash %s, retrying...", hash.Hex()))
				errAttempts++
				time.Sleep(time.Duration(errAttempts) * time.Second)
			}
		}
	}

	// skip if cache isn't provided
	if m.cache == nil {
		resp, err := getter(ctx, "")
		if err != nil {
			return nil, nil, err
		}
		block, err := m.unmarshalBlock(resp)
		return block, nil, err
	}

	// fetch with distributed mutex
	key := CacheKeyBlockByHash(m.chainID, hash)
	resp, err := m.cache.GetOrSetWithLockEx(ctx, key, getter, m.options.CacheExpiry)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		// Reorg ancestry must remain available during a cache outage.
		// The direct result deliberately bypasses cache reads and writes.
		resp, err = getter(ctx, "")
		if err != nil {
			return nil, nil, err
		}
	}
	block, err := m.unmarshalBlock(resp)
	return block, resp, err
}

func (m *Monitor) publish(ctx context.Context, events Blocks) error {
	// skip publish enqueuing if there are no subscribers
	m.mu.Lock()
	if len(m.subscribers) == 0 {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	// Check for trail-behind-head mode and set maxBlockNum if applicable
	maxBlockNum := uint64(0)
	if m.options.TrailNumBlocksBehindHead > 0 {
		maxBlockNum = m.LatestBlock().NumberU64() - uint64(m.options.TrailNumBlocksBehindHead)
	}

	// Enqueue
	err := m.publishQueue.enqueue(events)
	if err != nil {
		return err
	}

	// Publish events existing in the queue
	pubEvents, ok := m.publishQueue.dequeue(maxBlockNum)
	if ok {
		select {
		case m.publishCh <- pubEvents:
		case <-ctx.Done():
		}
	}

	return nil
}

func (m *Monitor) broadcast(events Blocks) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, sub := range m.subscribers {
		sub.ch.Send(events)
	}
}

func (m *Monitor) Subscribe(optLabel ...string) Subscription {
	m.mu.Lock()
	defer m.mu.Unlock()

	var label string
	if len(optLabel) > 0 {
		label = optLabel[0]
	}

	subscriber := &subscriber{
		ch: channel.NewUnboundedChan[Blocks](10, 2000, channel.Options{
			Logger:  m.log,
			Alerter: m.alert,
			Label:   label,
		}),
		done: make(chan struct{}),
	}

	subscriber.unsubscribe = func() {
		close(subscriber.done)
		subscriber.ch.Close()
		subscriber.ch.Flush()

		m.mu.Lock()
		defer m.mu.Unlock()

		for i, sub := range m.subscribers {
			if sub == subscriber {
				m.subscribers = append(m.subscribers[:i], m.subscribers[i+1:]...)
				return
			}
		}
	}

	m.subscribers = append(m.subscribers, subscriber)

	return subscriber
}

func (m *Monitor) Chain() *Chain {
	return m.chain
}

// LatestBlock will return the head block of the canonical chain
func (m *Monitor) LatestBlock() *Block {
	return m.chain.Head()
}

// LatestBlockNum returns the latest block number in the canonical chain
func (m *Monitor) LatestBlockNum() *big.Int {
	latestBlock := m.LatestBlock()
	if latestBlock == nil {
		return big.NewInt(0)
	} else {
		return big.NewInt(0).Set(latestBlock.Number())
	}
}

// LatestReadyBlock returns the latest block in the canonical chain
// which has block.OK state to true, as in all details are available for the block.
func (m *Monitor) LatestReadyBlock() *Block {
	return m.chain.ReadyHead()
}

// LatestReadyBlockNum returns the latest block number in the canonical chain
// which has block.OK state to true, as in all details are available for the block.
func (m *Monitor) LatestReadyBlockNum() *big.Int {
	latestBlock := m.LatestReadyBlock()
	if latestBlock == nil {
		return big.NewInt(0)
	} else {
		return big.NewInt(0).Set(latestBlock.Number())
	}
}

// LatestFinalBlock returns the latest block which has reached finality.
// The argument `numBlocksToFinality` should be a constant value of the number
// of blocks a particular chain needs to reach finality. Ie. on Polygon this
// value would be 120 and on Ethereum it would be 20. As the pubsub system
// publishes new blocks, this value will change, as the chain will progress
// forward. It's recommend / safe to call this method each time in a <-sub.Blocks()
// code block.
func (m *Monitor) LatestFinalBlock(numBlocksToFinality int) *Block {
	m.chain.mu.Lock()
	defer m.chain.mu.Unlock()

	n := len(m.chain.blocks)
	if n < numBlocksToFinality+1 {
		// not enough blocks have been monitored yet
		return nil
	} else {
		// return the block at finality position from the canonical chain
		return m.chain.blocks[n-numBlocksToFinality-1]
	}
}

func (m *Monitor) OldestBlockNum() *big.Int {
	oldestBlock := m.chain.Tail()
	if oldestBlock == nil {
		return big.NewInt(0)
	} else {
		return big.NewInt(0).Set(oldestBlock.Number())
	}
}

// GetBlock will search the retained blocks for the hash
func (m *Monitor) GetBlock(blockHash common.Hash) *Block {
	return m.chain.GetBlock(blockHash)
}

// GetTransaction will search within the retained canonical chain for the given transaction hash
// and will only return transactions which have not been removed from the chain via a reorg.
func (m *Monitor) GetTransaction(txnHash common.Hash) (*types.Transaction, Event) {
	return m.chain.GetTransaction(txnHash)
}

// GetAverageBlockTime returns the average block time in seconds (including fractions)
func (m *Monitor) GetAverageBlockTime() float64 {
	return m.chain.GetAverageBlockTime()
}

// FeeHistory approximates the behaviour of eth_feeHistory.
// It intentionally deviates from standard to avoid fetching transaction receipts.
// It uses transaction gas limits instead of actual gas used, and transaction priority fees instead of effective priority fees.
func (m *Monitor) FeeHistory(ctx context.Context, blockCount uint64, lastBlock *big.Int, rewardPercentiles []float64) (*ethereum.FeeHistory, error) {
	return m.chain.Blocks().FeeHistory(ctx, blockCount, lastBlock, rewardPercentiles)
}

func (m *Monitor) NumSubscribers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.subscribers)
}

func (m *Monitor) UnsubscribeAll(err error) {
	m.mu.Lock()
	var subs []*subscriber
	subs = append(subs, m.subscribers...)
	m.mu.Unlock()

	for _, sub := range subs {
		sub.err = err
		sub.Unsubscribe()
	}
}

// PurgeHistory clears all but the head of the chain. Useful for tests, but should almost
// never be used in a normal application.
func (m *Monitor) PurgeHistory() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.chain.blocks) > 1 {
		m.chain.mu.Lock()
		defer m.chain.mu.Unlock()
		m.chain.blocks = m.chain.blocks[1:1]
	}
}

func getChainID(ctx context.Context, provider ethrpc.Interface) (*big.Int, error) {
	var chainID *big.Int
	err := breaker.Do(ctx, func() error {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()

		id, err := provider.ChainID(ctx)
		if err != nil {
			return err
		}
		chainID = id
		return nil
	}, nil, 1*time.Second, 2, 3)

	if err != nil {
		return nil, err
	}

	return chainID, nil
}

func clampDuration(x, y time.Duration) time.Duration {
	if x > y {
		return x
	} else {
		return y
	}
}

func (m *Monitor) unmarshalBlock(blockPayload []byte) (*types.Block, error) {
	var block *types.Block

	var strictness ethrpc.StrictnessLevel
	getStrictnessLevel, ok := m.provider.(ethrpc.StrictnessLevelGetter)
	if !ok {
		// default to no validation if provider does not support strictness
		// level interface
		strictness = 0
	} else {
		strictness = getStrictnessLevel.StrictnessLevel()
	}

	err := ethrpc.IntoBlock(blockPayload, &block, strictness)
	if err != nil {
		return nil, err
	}

	if !m.settledHeaders.Load() && hasSettledHeight(blockPayload) {
		if m.settledHeaders.CompareAndSwap(false, true) {
			m.log.Info("ethmonitor: settled block headers detected (settledHeight present), header logsBloom will not be used to validate logs")
		}
	}
	return block, nil
}

// usesSettledHeaders reports whether settled block headers (ACP-194 / Avalanche
// Helicon) were detected, in which case header logsBloom does not describe the
// block's own logs and must not be trusted to validate them.
func (m *Monitor) usesSettledHeaders() bool {
	return m.settledHeaders.Load()
}

func (m *Monitor) unmarshalLogs(logsPayload []byte, expectLogs bool) ([]types.Log, error) {
	var logs []types.Log
	err := json.Unmarshal(logsPayload, &logs)
	if err != nil {
		return nil, err
	}
	// Some chains return JSON null instead of [] when there are no logs.
	// Preserve the original bloom guard for unfiltered queries: a nonzero
	// bloom means logs must be present, even after a successful RPC response.
	if len(logs) == 0 && expectLogs {
		return nil, fmt.Errorf("ethmonitor: filterLogs detected empty block-logs response but block bloom is set, ignoring node response")
	}
	if logs == nil {
		logs = []types.Log{}
	}
	return logs, nil
}
