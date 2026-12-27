package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/sync/errgroup"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type dataSetCostTarget struct {
	index    int
	clientID *types.BigInt
	shared   *DataSetRef
	record   *warmstorage.DataSetInfo
}

type dataSetCostSnapshotReader interface {
	GetDataSetWithMetadataAt(context.Context, types.BigInt, uint64) (*warmstorage.DataSetInfo, map[string]string, error)
}

func (s *Service) dataSetCostBlock(ctx context.Context, op string) (uint64, error) {
	if s.dataSetCostReader == nil || s.paymentToken == (common.Address{}) || s.recordKeeper == (common.Address{}) {
		return 0, fmt.Errorf("%s: %w: pricing by data set ID requires DataSetCostReader, PaymentToken and RecordKeeper", op, ErrUninitialized)
	}
	block, err := s.dataSetCostReader.BlockNumber(ctx)
	if err != nil {
		return 0, fmt.Errorf("%s: read block number: %w", op, err)
	}
	return block, nil
}

func (s *Service) readDataSetCostState(ctx context.Context, op string, payer common.Address, refs []ContextCostRef, targets []dataSetCostTarget) error {
	block, err := s.dataSetCostBlock(ctx, op)
	if err != nil {
		return err
	}
	return s.readDataSetCostStateAt(ctx, op, payer, refs, targets, block)
}

func (s *Service) readDataSetCostStateAt(ctx context.Context, op string, payer common.Address, refs []ContextCostRef, targets []dataSetCostTarget, block uint64) error {
	group, ctx := errgroup.WithContext(ctx)
	for _, target := range targets {
		group.Go(func() error {
			ref := &refs[target.index]
			if err := s.loadDataSetCost(ctx, payer, block, ref, target); err != nil {
				return fmt.Errorf("%s: refs[%d]: data set %s: %w", op, target.index, ref.DataSetID, err)
			}
			return nil
		})
	}
	return group.Wait()
}

func (s *Service) loadDataSetCost(ctx context.Context, payer common.Address, block uint64, ref *ContextCostRef, target dataSetCostTarget) error {
	id := *ref.DataSetID
	reader := s.dataSetCostReader
	var leaves *big.Int
	var leafErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		leaves, leafErr = reader.GetDataSetLeafCountAt(ctx, id, block)
	})
	info := target.record
	var err error
	if info == nil {
		info, err = reader.GetDataSetAt(ctx, id, block)
	}
	wg.Wait()
	ended := err == nil && info != nil && info.DataSetID.Equal(id) && info.PDPEndEpoch != 0
	if leafErr != nil && (!ended || !errors.Is(leafErr, ErrDataSetUnavailable)) {
		return fmt.Errorf("read leaf count: %w", leafErr)
	}
	if err != nil {
		return fmt.Errorf("read FWSS record: %w", err)
	}
	if shared := target.shared; shared != nil {
		err := shared.verifyUploadRecord(info, payer, true)
		if terminatedSharedDataSet(*shared, err) {
			ref.DataSetID = nil
			return nil
		}
		if err != nil {
			return err
		}
	} else {
		if info == nil || !info.DataSetID.Equal(id) {
			return fmt.Errorf("FWSS reader returned no matching record for data set %s", id)
		}
		if err := validateUploadTerms(id, info.PDPEndEpoch, info.HasDefaultStorageTerms()); err != nil {
			return err
		}
		if err := validateDataSetIdentity(info, payer, ref.Provider.ID, target.clientID, false); err != nil {
			return err
		}
	}
	switch {
	case leaves == nil || leaves.Sign() < 0:
		return fmt.Errorf("invalid leaf count %v", leaves)
	case info.PDPRailID.IsZero():
		return fmt.Errorf("FWSS returned a zero PDP rail ID")
	case info.LifecycleReserveBalance == nil || info.LifecycleReserveBalance.Sign() < 0:
		return fmt.Errorf("invalid lifecycle reserve balance %v", info.LifecycleReserveBalance)
	case info.PendingOneTimePayments == nil || info.PendingOneTimePayments.Sign() < 0:
		return fmt.Errorf("invalid pending one-time payments %v", info.PendingOneTimePayments)
	}

	rail, err := reader.GetRailAt(ctx, info.PDPRailID, block)
	if err != nil {
		return fmt.Errorf("read PDP rail %s: %w", info.PDPRailID, err)
	}
	if rail == nil || rail.From != payer || rail.Token != s.paymentToken || rail.Operator != s.recordKeeper {
		return fmt.Errorf("PDP rail %s does not match payer, token and operator", info.PDPRailID)
	}
	if rail.EndEpoch == nil || rail.EndEpoch.Sign() != 0 {
		return fmt.Errorf("invalid end epoch %v for active PDP rail %s", rail.EndEpoch, info.PDPRailID)
	}
	if txutil.ValidateUint256(rail.PaymentRate) != nil || txutil.ValidateUint256(rail.LockupPeriod) != nil {
		return fmt.Errorf("invalid payment rate or lockup period for PDP rail %s", info.PDPRailID)
	}
	ref.Pricing = &costs.DataSetPricing{
		StorageTermsID: new(*info.StorageTermsID),
		PaymentRate:    new(big.Int).Set(rail.PaymentRate),
		LockupPeriod:   new(big.Int).Set(rail.LockupPeriod),
	}
	ref.CurrentDataSetLeafCount = new(big.Int).Set(leaves)
	ref.CurrentLifecycleReserveBalance = new(big.Int).Set(info.LifecycleReserveBalance)
	ref.PendingOneTimePayments = new(big.Int).Set(info.PendingOneTimePayments)
	ref.PDPEndEpoch = new(info.PDPEndEpoch)
	return nil
}

func validateDataSetIdentity(info *warmstorage.DataSetInfo, payer common.Address, providerID types.BigInt, clientID *types.BigInt, shared bool) error {
	kind := ErrInvalidArgument
	if shared {
		kind = ErrDataSetCorrelationConflict
	}
	switch {
	case info.Payer != payer:
		return fmt.Errorf("%w: data set is not owned by payer %s", kind, payer)
	case !providerID.IsZero() && !providerID.Equal(info.ProviderID):
		return fmt.Errorf("%w: provider ID does not match data set", kind)
	case clientID != nil && !clientID.Equal(info.ClientDataSetID):
		return fmt.Errorf("%w: client data set ID does not match data set", kind)
	}
	return nil
}
