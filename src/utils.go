package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/mel"
	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/l1pricing"
	"github.com/offchainlabs/nitro/arbstate"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
)

var ErrEmptyDelayedMsg = errors.New("no delayed message loaded")
var ErrUnknownDelayedMsg = errors.New("reading unknown delayed message")
var ErrOverwritingDelayedMsg = errors.New("overwriting delayed message")
var ErrOverwritingSeqMsg = errors.New("overwriting sequencer message")
var ErrUnknownBatch = errors.New("reading unknown sequencer batch")
var ErrSubmissionTx = errors.New("Not Correct batch submssion tx")
var ErrBatchNotFound = errors.New("Batch not found")

// var sequencerBridgeABI

func getTxHash(parsedSequencerMsg *arbstate.SequencerMessage, delayedStart uint64, backend *MultiplexerBackend, chainId *big.Int, arbosVersion uint64) (txes types.Transactions, err error) {
	txHashes := make(types.Transactions, 0)
	delayedPos := delayedStart
	segments := parsedSequencerMsg.Segments
	for i := 0; i < len(segments); i++ {
		segment := segments[i]
		kind := segment[0]
		segment = segment[1:]
		if kind == arbstate.BatchSegmentKindL2Message || kind == arbstate.BatchSegmentKindL2MessageBrotli {

			if kind == arbstate.BatchSegmentKindL2MessageBrotli {
				decompressed, err := arbcompress.Decompress(segment, arbostypes.MaxL2MessageSize)
				if err != nil {
					log.Info("dropping compressed message", "err", err, "delayedMsg")
					return nil, err
				}
				segment = decompressed
			}

			// We don't need blockNumber and timestamp to calculate tx hash
			msg := &arbostypes.L1IncomingMessage{
				Header: &arbostypes.L1IncomingMessageHeader{
					Kind:        arbostypes.L1MessageType_L2Message,
					Poster:      l1pricing.BatchPosterAddress,
					BlockNumber: 0,
					Timestamp:   0,
					RequestId:   nil,
					L1BaseFee:   big.NewInt(0),
				},
				L2msg: segment,
			}

			txHash, err := arbos.ParseL2Transactions(msg, chainId, arbosVersion)
			if err != nil {
				return nil, err
			}
			txHashes = append(txHashes, txHash...)
		} else if kind == arbstate.BatchSegmentKindDelayedMessages {
			delayed, realErr := backend.ReadDelayedInbox(delayedPos)
			if realErr != nil {
				return nil, realErr
			}
			if delayed == nil {
				delayedPos += 1
				// Todo
				continue
			}
			// The tx of a BatchPostingReport msg depends on the ArbOS version, its format changed in ArbOS 50
			txHash, err := arbos.ParseL2Transactions(delayed, chainId, arbosVersion)
			if err != nil {
				delayedPos += 1
				continue
			}
			txHashes = append(txHashes, txHash...)

			delayedPos += 1

		} else if kind == arbstate.BatchSegmentKindAdvanceTimestamp || kind == arbstate.BatchSegmentKindAdvanceL1BlockNumber {
			fmt.Println("advance timestamp or l1 block number", "segment", segment)
			continue
		} else {
			log.Error("bad sequencer message segment kind", "segmentNum", i, "kind", kind)
			return nil, nil
		}
	}
	return txHashes, nil
}

// This function is not used yet. It was not usable before because rawLog was a private field in
// arbnode.SequencerInboxBatch, those fields are public in mel.SequencerInboxBatch now.
func getBatchFromSubmissionTx(tx *types.Receipt, seqFilter *bridgegen.SequencerInboxFilterer) (*mel.SequencerInboxBatch, error) {
	logs := tx.Logs

	sequencerBridgeABI, err := bridgegen.SequencerInboxMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	batchDeliveredID := sequencerBridgeABI.Events["SequencerBatchDelivered"].ID

	for _, log := range logs {
		// We just need SequencerBatchDelivered log here
		if log.Topics[0] != batchDeliveredID {
			continue
		}
		parsedLog, err := seqFilter.ParseSequencerBatchDelivered(*log)
		if err != nil {
			return nil, err
		}
		if !parsedLog.BatchSequenceNumber.IsUint64() {
			return nil, errors.New("sequencer inbox event has non-uint64 sequence number")
		}
		if !parsedLog.AfterDelayedMessagesRead.IsUint64() {
			return nil, errors.New("sequencer inbox event has non-uint64 delayed messages read")
		}

		seqNum := parsedLog.BatchSequenceNumber.Uint64()

		batch := &mel.SequencerInboxBatch{
			BlockHash:              log.BlockHash,
			ParentChainBlockNumber: log.BlockNumber,
			SequenceNumber:         seqNum,
			BeforeInboxAcc:         parsedLog.BeforeAcc,
			AfterInboxAcc:          parsedLog.AfterAcc,
			AfterDelayedAcc:        parsedLog.DelayedAcc,
			AfterDelayedCount:      parsedLog.AfterDelayedMessagesRead.Uint64(),
			RawLog:                 *log,
			TimeBounds:             parsedLog.TimeBounds,
			DataLocation:           mel.BatchDataLocation(parsedLog.DataLocation),
			BridgeAddress:          log.Address,
		}
		return batch, nil
	}
	return nil, ErrSubmissionTx
}

func getBatchSeqNumFromSubmission(tx *types.Receipt, seqFilter *bridgegen.SequencerInboxFilterer) (uint64, error) {
	logs := tx.Logs

	sequencerBridgeABI, err := bridgegen.SequencerInboxMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	batchDeliveredID := sequencerBridgeABI.Events["SequencerBatchDelivered"].ID

	for _, log := range logs {
		// We just need SequencerBatchDelivered log here
		if log.Topics[0] != batchDeliveredID {
			continue
		}
		parsedLog, err := seqFilter.ParseSequencerBatchDelivered(*log)
		if err != nil {
			return 0, err
		}
		if !parsedLog.BatchSequenceNumber.IsUint64() {
			return 0, errors.New("sequencer inbox event has non-uint64 sequence number")
		}
		if !parsedLog.AfterDelayedMessagesRead.IsUint64() {
			return 0, errors.New("sequencer inbox event has non-uint64 delayed messages read")
		}

		seqNum := parsedLog.BatchSequenceNumber.Uint64()
		return seqNum, nil
	}
	return 0, ErrSubmissionTx
}

// getDelayedCountBeforeBatch returns how many delayed messages were already read before the given batch, which is
// also the index of the first delayed message this batch can include.
func getDelayedCountBeforeBatch(ctx context.Context, client *ethclient.Client, seqInboxAddress common.Address, batch *mel.SequencerInboxBatch, sameBlockBatches map[uint64]*mel.SequencerInboxBatch) (uint64, error) {
	if batch.SequenceNumber == 0 {
		return 0, nil
	}
	// The previous batch may be posted in the same parent chain block as this one
	if prevBatch := sameBlockBatches[batch.SequenceNumber-1]; prevBatch != nil {
		return prevBatch.AfterDelayedCount, nil
	}
	// Otherwise the previous batch is the last one posted before this block, so we can read its count from the
	// sequencer inbox state right before this block. This avoids scanning the whole chain for the previous batch's
	// event, which many RPC providers reject.
	seqInbox, err := bridgegen.NewSequencerInboxCaller(seqInboxAddress, client)
	if err != nil {
		return 0, err
	}
	prevBlock := new(big.Int).SetUint64(batch.ParentChainBlockNumber - 1)
	count, err := seqInbox.TotalDelayedMessagesRead(&bind.CallOpts{Context: ctx, BlockNumber: prevBlock})
	if err != nil {
		return 0, fmt.Errorf("failed to read totalDelayedMessagesRead at block %v (the parent chain node needs to serve the state of that block): %w", prevBlock, err)
	}
	if !count.IsUint64() {
		return 0, errors.New("sequencer inbox returned non-uint64 delayed messages read")
	}
	return count.Uint64(), nil
}

// findDelayedMessageBlock returns the parent chain block in which the delayed message with the given index was
// delivered to the bridge, which is the first block whose delayedMessageCount is greater than the index.
// It only reads the bridge state at different blocks, so it doesn't depend on the eth_getLogs block range limit of
// the RPC provider. The message must be delivered within [lowBlock, highBlock].
func findDelayedMessageBlock(ctx context.Context, delayedBridge *arbnode.DelayedBridge, index uint64, lowBlock uint64, highBlock uint64) (uint64, error) {
	delivered := func(block uint64) (bool, error) {
		count, err := delayedBridge.GetMessageCount(ctx, new(big.Int).SetUint64(block))
		if err != nil {
			return false, fmt.Errorf("failed to read delayedMessageCount at block %d (the parent chain node needs to serve the state of that block): %w", block, err)
		}
		return count > index, nil
	}

	ok, err := delivered(highBlock)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("delayed msg %d is not delivered yet at block %d", index, highBlock)
	}

	// A delayed msg is usually delivered shortly before the batch which includes it, so we first walk back from
	// highBlock with a doubling step to get a small range, then binary search in that range.
	step := uint64(1)
	for highBlock > lowBlock {
		probe := lowBlock
		if highBlock-lowBlock > step {
			probe = highBlock - step
		}
		ok, err := delivered(probe)
		if err != nil {
			return 0, err
		}
		if !ok {
			lowBlock = probe + 1
			break
		}
		highBlock = probe
		step *= 2
	}
	for lowBlock < highBlock {
		mid := lowBlock + (highBlock-lowBlock)/2
		ok, err := delivered(mid)
		if err != nil {
			return 0, err
		}
		if ok {
			highBlock = mid
		} else {
			lowBlock = mid + 1
		}
	}
	return highBlock, nil
}

// lookupDelayedMessagesInRange gets all delayed messages delivered within [fromBlock, toBlock].
// Some RPC providers reject an eth_getLogs call if its block range is too large, so when a query fails we retry it
// with a smaller range until it is a single block.
func lookupDelayedMessagesInRange(ctx context.Context, delayedBridge *arbnode.DelayedBridge, fromBlock uint64, toBlock uint64) ([]*mel.DelayedInboxMessage, error) {
	var delayedMsgs []*mel.DelayedInboxMessage
	blocksPerQuery := toBlock - fromBlock + 1
	for from := fromBlock; from <= toBlock; {
		to := min(from+blocksPerQuery-1, toBlock)
		msgs, err := delayedBridge.LookupMessagesInRange(ctx, new(big.Int).SetUint64(from), new(big.Int).SetUint64(to), nil)
		if err != nil {
			if from == to {
				return nil, fmt.Errorf("failed to look up delayed msg in block %d: %w", from, err)
			}
			blocksPerQuery = (to - from + 1) / 2
			fmt.Println("Query of delayed msg failed, retrying with a smaller block range: ", blocksPerQuery, "err", err)
			continue
		}
		delayedMsgs = append(delayedMsgs, msgs...)
		from = to + 1
	}
	return delayedMsgs, nil
}

// setDelayedToBackendByIndexRange loads the delayed messages with index in [fromIndex, afterIndex) to backend.
// batchBlock is the parent chain block of the batch which includes them, they can't be delivered after it.
func setDelayedToBackendByIndexRange(ctx context.Context, client *ethclient.Client, bridgeAddress common.Address, deployedAt uint64, fromIndex uint64, afterIndex uint64, batchBlock uint64, backend *MultiplexerBackend, batchFetcher arbostypes.FallibleBatchFetcherWithParentBlock) error {
	if fromIndex >= afterIndex {
		fmt.Println("No new delayed msg in current batch")
		return nil
	}

	delayedBridge, err := arbnode.NewDelayedBridge(client, bridgeAddress, deployedAt)
	if err != nil {
		return err
	}

	// Find the blocks where the first and the last delayed msg of this batch were delivered
	fromBlock, err := findDelayedMessageBlock(ctx, delayedBridge, fromIndex, deployedAt, batchBlock)
	if err != nil {
		return err
	}
	toBlock, err := findDelayedMessageBlock(ctx, delayedBridge, afterIndex-1, fromBlock, batchBlock)
	if err != nil {
		return err
	}

	delayedMsgs, err := lookupDelayedMessagesInRange(ctx, delayedBridge, fromBlock, toBlock)
	if err != nil {
		return err
	}

	var found uint64
	for _, msg := range delayedMsgs {
		pos, err := msg.Message.Header.SeqNum()
		if err != nil {
			return err
		}
		// Those blocks may also have delayed messages which belong to other batches
		if pos < fromIndex || pos >= afterIndex {
			continue
		}
		// Fill in the batch gas fields if it is a `BatchPostingReport` msg, they are needed to calculate its tx hash
		if err := msg.Message.FillInBatchGasFieldsWithParentBlock(batchFetcher, msg.ParentChainBlockNumber); err != nil {
			return err
		}
		if _, err := backend.SetDelayedMsg(pos, msg.Message); err != nil {
			return err
		}
		found++
	}
	if found != afterIndex-fromIndex {
		return fmt.Errorf("expected %d delayed msg with index in [%d, %d) but only found %d in blocks [%d, %d]", afterIndex-fromIndex, fromIndex, afterIndex, found, fromBlock, toBlock)
	}

	fmt.Println("We got delayed messages: ", found)
	return nil
}
