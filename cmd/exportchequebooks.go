package cmd

import (
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethersphere/batch-export/pkg/chequebook"
	ethclient "github.com/ethersphere/batch-export/pkg/ethclientwrapper"
	"github.com/ethersphere/bee/v2/pkg/config"
	"github.com/spf13/cobra"
)

const (
	// mainnetFactoryStartBlock is the block that created the chequebook factory
	// on Gnosis. Bee's chain config does not hold it.
	mainnetFactoryStartBlock = 16515646

	// tokenDecimals is the number of decimals of the BZZ token.
	tokenDecimals = 16
)

func (c *command) initExportChequebooksCmd() error {
	var (
		startBlock      uint64
		endBlock        uint64
		rpcEndpoint     string
		maxRequest      int
		concurrency     int
		blockRangeLimit uint32
		batchSize       int
		outputFile      string
		includeEmpty    bool
		compress        bool
		retryMax        int
		retryDelay      time.Duration
	)

	cmd := &cobra.Command{
		Use:   "export-chequebooks",
		Short: "Export the chequebooks deployed by the Swarm factory, with their owners and balances.",
		Long: `Exports the chequebooks deployed by the Swarm chequebook factory to a JSON file, with the owner and
the withdrawable balance of each. Chequebooks without funds are left out unless --include-empty is set.

All contracts are read at the end block, so the endpoint must serve historical state. The output file is
written only when the export is complete. The default limits suit a public endpoint; raise --max-request,
--concurrency and --batch-size for a faster one.`,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			switch {
			case maxRequest <= 0:
				return fmt.Errorf("invalid --max-request %d: must be greater than zero", maxRequest)
			case concurrency <= 0:
				return fmt.Errorf("invalid --concurrency %d: must be greater than zero", concurrency)
			case blockRangeLimit == 0:
				return fmt.Errorf("invalid --block-range-limit %d: must be greater than zero", blockRangeLimit)
			case batchSize <= 0:
				return fmt.Errorf("invalid --batch-size %d: must be greater than zero", batchSize)
			case retryMax < 0:
				return fmt.Errorf("invalid --retry-max %d: must not be negative", retryMax)
			case retryDelay <= 0:
				return fmt.Errorf("invalid --retry-delay %s: must be greater than zero", retryDelay)
			}

			ctx := cmd.Context()

			ec, err := ethclient.NewClient(ctx, rpcEndpoint,
				ethclient.WithRateLimit(maxRequest),
				ethclient.WithLogger(c.log),
				ethclient.WithRetry(retryMax, retryDelay),
			)
			if err != nil {
				return fmt.Errorf("failed to connect to the Ethereum client: %w", err)
			}
			defer ec.Close()

			chainID, err := ec.ChainID(ctx)
			if err != nil {
				return fmt.Errorf("failed to get chainID: %w", err)
			}

			chainCfg, found := config.GetByChainID(chainID.Int64())
			if !found {
				return fmt.Errorf("chain config not found for chain ID %d", chainID.Int64())
			}

			if startBlock == 0 {
				if chainCfg.ChainID != config.Mainnet.ChainID {
					return fmt.Errorf("--start is required for chain ID %d: the start block of its factory is not known", chainCfg.ChainID)
				}
				startBlock = mainnetFactoryStartBlock
			}

			// Blocks after the finalized one can still be reorged.
			finalizedBlock, err := ec.FinalizedBlockNumber(ctx)
			if err != nil {
				return fmt.Errorf("failed to get finalized block number: %w", err)
			}
			if endBlock == 0 {
				endBlock = finalizedBlock
			}
			if endBlock > finalizedBlock {
				return fmt.Errorf("invalid --end %d: the latest finalized block is %d", endBlock, finalizedBlock)
			}
			if startBlock > endBlock {
				return fmt.Errorf("start block (%d) cannot be greater than end block (%d)", startBlock, endBlock)
			}

			file, err := chequebook.CreateFile(outputFile, compress)
			if err != nil {
				return err
			}
			defer func() {
				if cerr := file.Close(); cerr != nil {
					c.log.Warning("failed to remove temporary output file", "error", cerr)
				}
			}()

			c.log.Info("Retrieving chequebooks", "factory", chainCfg.CurrentFactoryAddress, "startBlock", startBlock, "endBlock", endBlock)

			result, err := chequebook.Collect(ctx, ec, chequebook.Options{
				Factory:         chainCfg.CurrentFactoryAddress,
				StartBlock:      startBlock,
				EndBlock:        endBlock,
				BlockRangeLimit: blockRangeLimit,
				BatchSize:       batchSize,
				Concurrency:     concurrency,
				IncludeEmpty:    includeEmpty,
				Logger:          c.log,
			})
			if err != nil {
				return fmt.Errorf("error retrieving chequebooks: %w", err)
			}
			if n := len(result.Unreadable); n > 0 {
				c.log.Warning("some chequebooks gave no valid answer; they are listed as unreadable in the output", "count", n)
			}

			size, gzipSize, err := file.Commit(chequebook.Metadata{
				ChainID:       chainCfg.ChainID,
				Factory:       chainCfg.CurrentFactoryAddress,
				StartBlock:    startBlock,
				EndBlock:      endBlock,
				IncludesEmpty: includeEmpty,
			}, result)
			if err != nil {
				return err
			}

			return printChequebookSummary(cmd.OutOrStdout(), result, chainCfg.SwarmTokenSymbol, endBlock, outputFile, size, gzipSize)
		},
	}

	cmd.Flags().Uint64VarP(&startBlock, "start", "", 0, "Start block (uses the factory start block if 0; required on chains other than Gnosis)")
	cmd.Flags().Uint64VarP(&endBlock, "end", "", 0, "End block, at which contracts are also read (optional, uses latest finalized block if 0)")
	cmd.Flags().StringVarP(&rpcEndpoint, "endpoint", "e", "https://rpc.gnosischain.com", "Ethereum based RPC endpoint URL; must serve historical state")
	cmd.Flags().IntVarP(&maxRequest, "max-request", "m", 15, "Max RPC requests/sec")
	cmd.Flags().IntVarP(&concurrency, "concurrency", "", 4, "Max contract reads in flight at once")
	cmd.Flags().Uint32VarP(&blockRangeLimit, "block-range-limit", "b", 250000, "Max blocks per log query; reduced automatically where the endpoint rejects it")
	cmd.Flags().IntVarP(&batchSize, "batch-size", "", 500, "Max chequebooks per contract read; reduced automatically where the endpoint rejects it")
	cmd.Flags().StringVarP(&outputFile, "output", "o", "chequebooks.json", "Output file path (JSON)")
	cmd.Flags().BoolVarP(&includeEmpty, "include-empty", "", false, "Include chequebooks without funds")
	cmd.Flags().BoolVarP(&compress, "compress", "c", false, "Also write a GZIP copy")
	cmd.Flags().IntVarP(&retryMax, "retry-max", "", 8, "Max retries per RPC request on transient network errors (0 disables retrying)")
	cmd.Flags().DurationVarP(&retryDelay, "retry-delay", "", ethclient.DefaultRetryDelay, "Delay before the first retry, doubling per retry up to 30s")

	c.root.AddCommand(cmd)

	return nil
}

func printChequebookSummary(w io.Writer, r *chequebook.Result, symbol string, lastBlock uint64, path string, size, gzipSize int64) error {
	total := new(big.Int)
	owned := make(map[common.Address]int)
	several := 0
	for _, cb := range r.Chequebooks {
		total.Add(total, cb.Balance)
		owned[cb.Owner]++
		if owned[cb.Owner] == 2 {
			several++
		}
	}

	_, err := fmt.Fprintf(w, `Chequebooks deployed:   %d
Chequebooks with funds: %d
Chequebooks exported:   %d
Chequebooks unreadable: %d
Owners (exported):      %d
  with more than one:   %d
Total balance:          %s %s
Last block:             %d
File:                   %s
File size:              %d bytes
Gzip size:              %d bytes
`, r.Deployed, r.Funded, len(r.Chequebooks), len(r.Unreadable), len(owned), several,
		formatTokens(total), symbol, lastBlock, path, size, gzipSize)
	return err
}

// formatTokens returns the exact amount in whole tokens, without trailing zeros.
func formatTokens(amount *big.Int) string {
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(tokenDecimals), nil)
	whole, fraction := new(big.Int).QuoRem(amount, unit, new(big.Int))
	if fraction.Sign() == 0 {
		return whole.String()
	}
	return whole.String() + "." + strings.TrimRight(fmt.Sprintf("%0*s", tokenDecimals, fraction), "0")
}
