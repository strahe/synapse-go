package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestDataSetTerminationRejectsUnverifiedTarget(t *testing.T) {
	id, clientID := testID(4321), testID(33)
	hash := common.HexToHash("0x1234")
	provider := testProvider()
	pc := mustProviderContext(t, &fakePDPProviderClient{
		waitForCreatedFn: func(context.Context, string, time.Duration) (*pdp.CreateDataSetStatus, error) {
			return &pdp.CreateDataSetStatus{CreateMessageHash: hash, DataSetID: &id}, nil
		},
	})
	created, err := pc.WaitForDataSetCreated(t.Context(), provider.ServiceURL+"/pdp/data-sets/created/"+hash.Hex(), clientID)
	if err != nil {
		t.Fatal(err)
	}

	record := warmstorage.DataSetInfo{DataSetID: id, ClientDataSetID: clientID, ProviderID: provider.ID, Payer: testPayer()}
	other := func(change func(*warmstorage.DataSetInfo)) FWSSDataSetReader {
		info := record
		change(&info)
		return fakeTerminationDataSetReader{info: &info}
	}
	readErr := errors.New("record read failed")
	for _, api := range []struct {
		name         string
		direct, wait bool
	}{
		{"submit/relay", false, false},
		{"submit/direct", true, false},
		{"terminate/relay", false, true},
		{"terminate/direct", true, true},
	} {
		check := func(t *testing.T, ctx context.Context, payer common.Address, reader FWSSDataSetReader, want error) {
			t.Helper()
			signer := &trackingStorageSigner{inner: mustTestSigner(t)}
			term := &fakeFWSSTerminator{}
			pay := &fakeTerminationPaymentReader{account: &payments.AccountState{}}
			client := &fakePDPProviderClient{
				terminateServiceFn: func(context.Context, pdp.TerminateServiceRequest) (*pdp.TerminateServiceResult, error) {
					t.Fatal("sent termination request")
					return nil, nil
				},
			}
			ds, err := newDataSetContext(provider, client, signer, created.DataSet,
				WithPayer(payer), WithChainID(314159), WithRecordKeeper(testRecordKeeper()),
				WithFWSSDataSetReader(reader), WithFWSSTerminator(term),
				WithPaymentStateReader(pay, fakeTerminationEpochReader{}, common.HexToAddress("0x9999")),
			)
			if err != nil {
				t.Fatal(err)
			}
			opts := &TerminateServiceOptions{SkipProvider: api.direct, OnSubmitted: func(TerminateServiceSubmission) {
				t.Fatal("unexpected submission callback")
			}}
			if api.wait {
				var result *TerminateServiceResult
				result, err = ds.TerminateService(ctx, opts)
				if result != nil {
					t.Fatalf("unexpected result: %+v", result)
				}
			} else {
				var sub *TerminateServiceSubmission
				sub, err = ds.SubmitTerminateService(ctx, opts)
				if sub != nil {
					t.Fatalf("unexpected submission: %+v", sub)
				}
			}
			if signer.calls != 0 || term.called || term.waitCalls != 0 || pay.owner != (common.Address{}) {
				t.Fatalf("unexpected work: signatures=%d direct=%v waits=%d payment owner=%s", signer.calls, term.called, term.waitCalls, pay.owner)
			}
			staged, ok := errors.AsType[*TerminateServiceError](err)
			if !ok || staged.Stage != TerminateServiceStagePrepare || staged.Submission != nil || staged.Receipt != nil || !errors.Is(err, want) {
				t.Fatalf("got %v, want preparation failure with %v", err, want)
			}
			if errors.Is(err, ErrDataSetUnavailable) && errors.Is(err, ErrInvalidArgument) {
				t.Fatal("unavailable record classified as caller error")
			}
		}
		for _, tc := range []struct {
			name   string
			reader FWSSDataSetReader
			want   error
		}{
			{"missing reader", nil, ErrUninitialized},
			{"read failed", &fakeFWSSDataSetReader{infoErr: readErr}, readErr},
			{"not found", &fakeFWSSDataSetReader{infoErr: warmstorage.ErrNotFound}, warmstorage.ErrNotFound},
			{"nil record", fakeTerminationDataSetReader{}, ErrDataSetUnavailable},
			{"record ID", other(func(i *warmstorage.DataSetInfo) { i.DataSetID = testID(4322) }), ErrDataSetUnavailable},
			{"client ID", other(func(i *warmstorage.DataSetInfo) { i.ClientDataSetID = testID(99) }), ErrInvalidArgument},
			{"provider", other(func(i *warmstorage.DataSetInfo) { i.ProviderID = testID(2) }), ErrInvalidArgument},
			{"payer", other(func(i *warmstorage.DataSetInfo) { i.Payer = provider.Payee }), ErrInvalidArgument},
		} {
			t.Run(api.name+"/"+tc.name, func(t *testing.T) {
				check(t, t.Context(), testPayer(), tc.reader, tc.want)
			})
		}
		t.Run(api.name+"/missing payer", func(t *testing.T) {
			check(t, t.Context(), common.Address{}, fakeTerminationDataSetReader{info: &record}, ErrInvalidArgument)
		})
		t.Run(api.name+"/already canceled", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			reader := &fakeFWSSDataSetReader{info: &record}
			check(t, ctx, testPayer(), reader, context.Canceled)
			if reader.calls != 0 {
				t.Fatal("read after cancellation")
			}
		})
		t.Run(api.name+"/canceled during read", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reader := terminationRecoveryReader{read: func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, error) {
				cancel()
				return &record, nil
			}}
			check(t, ctx, testPayer(), reader, context.Canceled)
		})
	}
}

type cancelOnAccountRead struct{ cancel context.CancelFunc }

func (r cancelOnAccountRead) AccountInfo(context.Context, common.Address, common.Address) (*payments.AccountState, error) {
	r.cancel()
	return &payments.AccountState{}, nil
}

func TestDataSetTerminationCanceledBeforeSigning(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	signer := &trackingStorageSigner{inner: mustTestSigner(t)}
	client := &fakePDPProviderClient{
		terminateServiceFn: func(context.Context, pdp.TerminateServiceRequest) (*pdp.TerminateServiceResult, error) {
			t.Fatal("relayed termination after cancellation")
			return nil, nil
		},
	}
	ref := testDataSetRef(testID(7), testID(0))
	ds, err := newDataSetContext(testProvider(), client, signer, ref,
		WithPayer(testPayer()), WithChainID(314159), WithRecordKeeper(testRecordKeeper()),
		WithFWSSDataSetReader(terminationDataSetReader(ref.DataSetID(), testPayer())),
		WithPaymentStateReader(cancelOnAccountRead{cancel}, fakeTerminationEpochReader{}, common.HexToAddress("0x9999")),
	)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := ds.SubmitTerminateService(ctx, nil)
	staged, ok := errors.AsType[*TerminateServiceError](err)
	if !ok || staged.Stage != TerminateServiceStagePrepare || !errors.Is(err, context.Canceled) || sub != nil || signer.calls != 0 {
		t.Fatalf("submission=%+v err=%v signatures=%d", sub, err, signer.calls)
	}
}

func TestDataSetTerminationRechecksBoundTarget(t *testing.T) {
	ref := testDataSetRef(testID(7), testID(0))
	reader := terminationDataSetReader(ref.DataSetID(), testPayer())
	term := &fakeFWSSTerminator{res: &types.WriteResult{Hash: common.HexToHash("0x1234")}}
	ds := mustDataSetContext(t, &fakePDPProviderClient{}, ref, WithFWSSDataSetReader(reader), WithFWSSTerminator(term))
	opts := &TerminateServiceOptions{SkipProvider: true}
	sub, err := ds.SubmitTerminateService(t.Context(), opts)
	if err != nil || sub == nil || !sub.Accepted || !term.called || reader.calls != 1 {
		t.Fatalf("first submission=%+v err=%v reads=%d", sub, err, reader.calls)
	}

	term.called = false
	reader.info.ClientDataSetID = testID(99)
	sub, err = ds.SubmitTerminateService(t.Context(), opts)
	if !errors.Is(err, ErrInvalidArgument) || sub != nil || term.called || reader.calls != 2 {
		t.Fatalf("stale submission=%+v err=%v reads=%d sent=%t", sub, err, reader.calls, term.called)
	}
}

func TestDataSetTerminationAlreadyTerminated(t *testing.T) {
	ref := testDataSetRef(testID(7), testID(33))
	info := &warmstorage.DataSetInfo{
		DataSetID: ref.DataSetID(), ClientDataSetID: ref.ClientDataSetID(),
		ProviderID: ref.ProviderID(), Payer: testPayer(), PDPEndEpoch: 42,
	}
	already := &pdp.ServiceAlreadyTerminatedError{ServiceTerminationEpoch: info.PDPEndEpoch}
	client := &fakePDPProviderClient{
		terminateServiceFn: func(context.Context, pdp.TerminateServiceRequest) (*pdp.TerminateServiceResult, error) {
			return nil, already
		},
	}
	pay := &fakeTerminationPaymentReader{account: &payments.AccountState{}}
	ds := mustWritableDataSetContext(t, client, ref, WithFWSSDataSetReader(fakeTerminationDataSetReader{info: info}),
		WithPaymentStateReader(pay, fakeTerminationEpochReader{}, common.HexToAddress("0x9999")))
	if sub, err := ds.SubmitTerminateService(t.Context(), nil); sub != nil || !errors.Is(err, already) {
		t.Fatalf("submission=%+v err=%v", sub, err)
	}
	result, err := ds.TerminateService(t.Context(), nil)
	if err != nil || result == nil || result.EndEpoch != info.PDPEndEpoch || pay.owner != testPayer() {
		t.Fatalf("result=%+v err=%v payer=%s", result, err, pay.owner)
	}
}
