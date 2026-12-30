package ethclientwrapper

import (
	"context"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethersphere/bee/v2/pkg/log"
	"golang.org/x/time/rate"
)

type Client struct {
	*ethclient.Client
	limiter *rate.Limiter
	logger  log.Logger
	retry   retryConfig
	rawURL  string
	mu      sync.Mutex
}

type ClientOption func(*Client)

// WithRateLimit sets the rate limit for the Ethereum client.
func WithRateLimit(requestsPerSecond int) ClientOption {
	return func(c *Client) {
		c.limiter = rate.NewLimiter(rate.Limit(requestsPerSecond), requestsPerSecond)
	}
}

// WithLogger sets a logger for the Ethereum client.
func WithLogger(logger log.Logger) ClientOption {
	return func(c *Client) {
		c.logger = logger
	}
}

// WithRetry retries requests that fail with a transient error, such as a
// timed out TLS handshake. maxRetries is the number of retries attempted after
// the initial request, 0 disables retrying. baseDelay is the delay before the
// first retry, doubling for every further retry.
func WithRetry(maxRetries int, baseDelay time.Duration) ClientOption {
	return func(c *Client) {
		c.retry = newRetryConfig(maxRetries, baseDelay)
	}
}

// NewClient creates a new Ethereum client with possible rate limiting.
func NewClient(ctx context.Context, rawURL string, opts ...ClientOption) (*Client, error) {
	ethclient, err := ethclient.DialContext(ctx, rawURL)
	if err != nil {
		return nil, err
	}

	c := &Client{
		Client:  ethclient,
		rawURL:  rawURL,
		limiter: nil,
		logger:  log.Noop,
	}

	for _, option := range opts {
		option(c)
	}

	return c, nil
}

// Close closes the underlying Ethereum client.
func (c *Client) Close() {
	c.Client.Close()
}

func (c *Client) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]types.Log, error) {
	return retryCall(ctx, c.retryConfigFor("FilterLogs"), func() ([]types.Log, error) {
		c.mu.Lock()
		defer c.mu.Unlock()

		if err := c.applyRateLimit(ctx); err != nil {
			return nil, err
		}

		return c.Client.FilterLogs(ctx, q)
	})
}

func (c *Client) BlockNumber(ctx context.Context) (uint64, error) {
	return retryCall(ctx, c.retryConfigFor("BlockNumber"), func() (uint64, error) {
		c.mu.Lock()
		defer c.mu.Unlock()

		if err := c.applyRateLimit(ctx); err != nil {
			return 0, err
		}

		return c.Client.BlockNumber(ctx)
	})
}

// FinalizedBlockNumber returns the number of the latest finalized block.
func (c *Client) FinalizedBlockNumber(ctx context.Context) (uint64, error) {
	return retryCall(ctx, c.retryConfigFor("FinalizedBlockNumber"), func() (uint64, error) {
		c.mu.Lock()
		defer c.mu.Unlock()

		if err := c.applyRateLimit(ctx); err != nil {
			return 0, err
		}

		header, err := c.HeaderByNumber(ctx, big.NewInt(rpc.FinalizedBlockNumber.Int64()))
		if err != nil {
			return 0, err
		}
		return header.Number.Uint64(), nil
	})
}

func (c *Client) ChainID(ctx context.Context) (*big.Int, error) {
	return retryCall(ctx, c.retryConfigFor("ChainID"), func() (*big.Int, error) {
		c.mu.Lock()
		defer c.mu.Unlock()

		if err := c.applyRateLimit(ctx); err != nil {
			return nil, err
		}

		return c.Client.ChainID(ctx)
	})
}

// CallContract executes a read-only contract call at the given block. Unlike
// the methods above it does not hold the client lock, so calls can run
// concurrently; the rate limiter is safe for concurrent use.
func (c *Client) CallContract(ctx context.Context, msg ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return retryCall(ctx, c.retryConfigFor("CallContract"), func() ([]byte, error) {
		if err := c.applyRateLimit(ctx); err != nil {
			return nil, err
		}

		return c.Client.CallContract(ctx, msg, blockNumber)
	})
}

// CodeAt returns the code of the account at the given block. Like
// CallContract, it does not hold the client lock.
func (c *Client) CodeAt(ctx context.Context, account common.Address, blockNumber *big.Int) ([]byte, error) {
	return retryCall(ctx, c.retryConfigFor("CodeAt"), func() ([]byte, error) {
		if err := c.applyRateLimit(ctx); err != nil {
			return nil, err
		}

		return c.Client.CodeAt(ctx, account, blockNumber)
	})
}

// NonceAt returns the nonce of the account at the given block. Like
// CallContract, it does not hold the client lock.
func (c *Client) NonceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (uint64, error) {
	return retryCall(ctx, c.retryConfigFor("NonceAt"), func() (uint64, error) {
		if err := c.applyRateLimit(ctx); err != nil {
			return 0, err
		}

		return c.Client.NonceAt(ctx, account, blockNumber)
	})
}

// retryConfigFor returns the retry config for the named call, reporting every
// retry through the client logger.
func (c *Client) retryConfigFor(call string) retryConfig {
	cfg := c.retry
	cfg.onRetry = func(attempt int, delay time.Duration, err error) {
		c.logger.Warning("retrying rpc call", "call", call, "attempt", attempt, "retry_in", delay, "error", err)
	}
	return cfg
}

// applyRateLimit checks if the limiter is set and applies the rate limit.
func (c *Client) applyRateLimit(ctx context.Context) error {
	if c.limiter != nil {
		return c.limiter.Wait(ctx)
	}
	return nil
}
