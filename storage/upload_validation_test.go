package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/internal/fwssrecovery"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func sharedUploadService(t *testing.T, mode string, reader FWSSDataSetReader) *Service {
	t.Helper()
	opts := Options{FWSSDataSetReader: reader}
	if mode == "batched" {
		opts.UploadBatcher = chainCheckUploadBatcher(t)
	}
	return mustNewService(t, opts)
}

func setConflictingUploadRecords(sp *directUploadSP, reader *fakeFWSSDataSetReader, conflict string) {
	reader.info = new(*sp.reader.info)
	switch conflict {
	case "payer":
		reader.info.Payer = testProvider().Payee
	case "service ended":
		reader.info.PDPEndEpoch = 42
	case "context ended":
		sp.reader.info.PDPEndEpoch = 42
	}
}

func requireUploadReaderConflict(t *testing.T, err error, id types.BigInt, conflict string) {
	t.Helper()
	if !errors.Is(err, ErrDataSetCorrelationConflict) {
		t.Fatalf("expected a shared record conflict, got %v", err)
	}
	if conflict != "payer" {
		requireDataSetPDPPaymentTerminated(t, err, id, 42)
	}
}

func TestSharedUploadChecksBothReadersBeforeStore(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		for _, conflict := range []string{"payer", "service ended", "context ended"} {
			t.Run(mode+"/"+conflict, func(t *testing.T) {
				sp := newDirectUploadSP(t, 58)
				reader := &fakeFWSSDataSetReader{}
				svc := sharedUploadService(t, mode, reader)
				sp.upload(t, svc, sp.target, 'a', true)
				setConflictingUploadRecords(sp, reader, conflict)
				calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
				svc.costCalc, svc.paymentToken = calc, common.HexToAddress("0x5005")
				svc.dataSetCostReader = &prepareCostReader{info: reader.info, leaves: big.NewInt(4)}
				quote, quoteErr := svc.Prepare(t.Context(), &PrepareOptions{Contexts: []StorageContext{sp.target}, PieceSizes: []uint64{127}})
				if quote != nil || !errors.Is(quoteErr, ErrDataSetCorrelationConflict) || len(calc.gotRefs) != 0 {
					t.Errorf("expected conflict before pricing, got %+v, %v", quote, quoteErr)
				}
				data := bytes.NewReader(bytes.Repeat([]byte{'b'}, 127))
				_, err := svc.UploadToContexts(t.Context(), data, []StorageContext{sp.target}, nil)
				if err == nil || data.Len() != 127 || len(sp.writes) != 1 || !reader.gotID.Equal(sp.reader.info.DataSetID) {
					t.Fatalf("service read=%s, unread=%d, writes=%d, err=%v, want rejection before store", reader.gotID, data.Len(), len(sp.writes), err)
				}
				requireUploadReaderConflict(t, err, sp.reader.info.DataSetID, conflict)
				sp.reader.info.PDPEndEpoch = 0
				reader.info = sp.reader.info
				sp.upload(t, svc, sp.target, 'c', false)
			})
		}
	}
}

func TestSharedUploadDoesNotRepeatReaderChecks(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		t.Run(mode, func(t *testing.T) {
			reads := func(shared bool) int {
				sp := newDirectUploadSP(t, 58)
				var reader FWSSDataSetReader
				if shared {
					reader = sp.reader
				}
				svc := sharedUploadService(t, mode, reader)
				sp.upload(t, svc, sp.target, 'a', true)
				sp.upload(t, svc, sp.target, 'b', false)
				return sp.reader.calls
			}
			if want, got := reads(false), reads(true); got != want {
				t.Fatalf("reads with the same reader = %d, want %d as with only the context reader", got, want)
			}
		})
	}
}

func TestPrepareValidatesOnlySharedAppends(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		t.Run(mode, func(t *testing.T) {
			sp := newDirectUploadSP(t, 58)
			svc := sharedUploadService(t, mode, nil)
			calc := &stubCostCalc{out: &costs.MultiContextCosts{DepositNeeded: big.NewInt(1)}}
			svc.costCalc, svc.funder, svc.paymentToken = calc, &mutatingFunder{}, common.HexToAddress("0x5005")
			svc.dataSetCostReader = &prepareCostReader{info: sp.reader.info, leaves: big.NewInt(4)}
			sp.upload(t, svc, sp.target, 'a', true)
			validator := &fakeDataSetValidator{err: ErrDataSetUnavailable}
			sp.target.core.dataSetValidator = validator
			opts := &PrepareOptions{Contexts: []StorageContext{sp.target}, PieceSizes: []uint64{127}}
			quote, err := svc.Prepare(t.Context(), opts)
			if quote != nil || !errors.Is(err, validator.err) || len(calc.gotRefs) != 0 ||
				len(validator.calls) != 1 || !validator.calls[0].Equal(sp.reader.info.DataSetID) {
				t.Fatalf("expected validator rejection before pricing, got %+v, %v, checks=%v", quote, err, validator.calls)
			}

			sp.reader.info.PDPEndEpoch = 42
			quote, err = svc.Prepare(t.Context(), opts)
			if err != nil || quote == nil || quote.Transaction == nil || len(validator.calls) != 1 ||
				len(calc.gotRefs) != 1 || !calc.gotRefs[0].IsNewDataSet {
				t.Fatalf("expected new data set pricing without another check, got %+v, %v, checks=%v", quote, err, validator.calls)
			}
		})
	}
}

func TestSharedUploadValidatesBeforeStore(t *testing.T) {
	for _, mode := range []string{"standalone", "direct", "batched"} {
		t.Run(mode, func(t *testing.T) {
			sp := newDirectUploadSP(t, 58)
			var svc *Service
			if mode != "standalone" {
				svc = sharedUploadService(t, mode, nil)
			}
			sp.upload(t, svc, sp.target, 'a', true)
			validator := &fakeDataSetValidator{err: ErrDataSetUnavailable}
			sp.target.core.dataSetValidator = validator
			data := bytes.NewReader(bytes.Repeat([]byte{'b'}, 127))
			var err error
			if svc == nil {
				_, err = sp.target.Upload(t.Context(), data, nil)
			} else {
				_, err = svc.UploadToContexts(t.Context(), data, []StorageContext{sp.target}, nil)
			}
			if !errors.Is(err, ErrDataSetUnavailable) || data.Len() != 127 || len(sp.writes) != 1 ||
				len(validator.calls) == 0 || !validator.calls[0].Equal(sp.reader.info.DataSetID) {
				t.Fatalf("validated=%v, unread=%d, writes=%d, err=%v, want rejection before store", validator.calls, data.Len(), len(sp.writes), err)
			}
		})
	}
}

func TestUploadToContextsValidatesBoundPrimaryBeforeStore(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		t.Run(mode, func(t *testing.T) {
			svc := sharedUploadService(t, mode, nil)
			primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
			validator := &fakeDataSetValidator{}
			primary.target.core.dataSetValidator = validator
			bound, err := primary.target.bindSnapshot(testCommitDataSetRef(58, 158), nil, dataSetBinding{payer: testPayer()})
			if err != nil {
				t.Fatal(err)
			}
			secondary.target.core.dataSetValidator = &fakeDataSetValidator{err: ErrDataSetUnavailable}
			other, err := secondary.target.ForDataSet(testCommitDataSetRef(12, 112))
			if err != nil {
				t.Fatal(err)
			}
			targets := []StorageContext{bound, other}
			unmanaged := &warmstorage.DataSetNotManagedError{DataSetID: bound.ref.DataSetID()}
			for _, want := range []error{ErrDataSetUnavailable, unmanaged, io.ErrUnexpectedEOF} {
				validator.err = want
				data := bytes.NewReader(bytes.Repeat([]byte{'a'}, 127))
				result, err := svc.UploadToContexts(t.Context(), data, targets, nil)
				if result != nil || !errors.Is(err, want) || data.Len() != 127 || len(primary.writes) != 0 || len(secondary.pulls) != 0 {
					t.Fatalf("want %v before store, got %+v, %v, unread=%d, writes=%d, pulls=%d", want, result, err, data.Len(), len(primary.writes), len(secondary.pulls))
				}
			}

			validator.err = nil
			data := bytes.NewReader(bytes.Repeat([]byte{'b'}, 127))
			_, err = svc.UploadToContexts(t.Context(), data, targets[:1], &UploadToContextsOptions{
				OnStored: func(types.BigInt, cid.Cid) { validator.err = ErrDataSetUnavailable },
			})
			if !errors.Is(err, ErrDataSetUnavailable) || data.Len() != 0 || len(primary.writes) != 0 {
				t.Fatalf("expected rejection after store and before commit, got %v, unread=%d, writes=%d", err, data.Len(), len(primary.writes))
			}

			validator.err = nil
			result, err := svc.UploadToContexts(t.Context(), bytes.NewReader(bytes.Repeat([]byte{'c'}, 127)), targets, nil)
			if err != nil || !result.PartialSuccess() || len(primary.writes) != 1 || primary.writes[0].create ||
				len(result.FailedAttempts) != 1 || !errors.Is(result.FailedAttempts[0].Err, ErrDataSetUnavailable) {
				t.Fatalf("expected primary append despite unavailable secondary, got %+v, %v", result, err)
			}
		})
	}
}

func TestSharedUploadValidatesSecondaryBeforeSigning(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		for _, conflict := range []string{"validator", "payer", "service ended", "context ended"} {
			t.Run(mode+"/"+conflict, func(t *testing.T) {
				primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
				reader := &fakeFWSSDataSetReader{info: secondary.reader.info}
				validator := &fakeDataSetValidator{}
				secondary.target.core.dataSetValidator = validator
				signer := &atomicStorageSigner{StorageSigner: mustTestSigner(t)}
				primary.target.core.signer, secondary.target.core.signer = signer, signer
				opts := Options{FWSSDataSetReader: reader}
				if mode == "batched" {
					opts.UploadBatcher = mustUploadBatcher(t, serviceTestIdentity(), signer, WithUploadIdleWait(0))
				}
				svc := mustNewService(t, opts)
				if conflict == "validator" {
					secondary.upload(t, svc, secondary.target, 'a', true)
				}
				var signaturesPerCreate int32
				onStored := func(types.BigInt, cid.Cid) {
					if conflict == "validator" {
						validator.err = ErrDataSetUnavailable
					} else {
						secondary.upload(t, svc, secondary.target, 'a', true)
						setConflictingUploadRecords(secondary, reader, conflict)
					}
					signaturesPerCreate = signer.calls.Swap(0)
				}
				targets := []StorageContext{primary.target, secondary.target}
				data := bytes.NewReader(bytes.Repeat([]byte{'b'}, 127))
				result, err := svc.UploadToContexts(t.Context(), data, targets, &UploadToContextsOptions{OnStored: onStored})
				if err != nil || !result.PartialSuccess() || len(result.FailedAttempts) != 1 || result.FailedAttempts[0].Stage != CopyStagePresign ||
					len(secondary.pulls) != 0 || len(secondary.writes) != 1 || signer.calls.Load() != signaturesPerCreate {
					t.Fatalf("expected only primary signing, got %+v, %v, signatures=%d, pulls=%d, writes=%d", result, err, signer.calls.Load(), len(secondary.pulls), len(secondary.writes))
				}
				failure := result.FailedAttempts[0].Err
				if conflict != "validator" {
					requireUploadReaderConflict(t, failure, secondary.reader.info.DataSetID, conflict)
				} else if !errors.Is(failure, ErrDataSetUnavailable) {
					t.Fatalf("expected validator error, got %v", failure)
				}
			})
		}
	}
}

func TestBatchKeepsServiceReadersSeparate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := chainCheckUploadBatcher(t, WithoutUploadIdleWait())
		sp := newDirectUploadSP(t, 58)
		ref := testCommitDataSetRefWithClientID(t, 58, 158, testID(7))
		sp.reader.info.ClientDataSetID = ref.ClientDataSetID()
		sp.target.core.dataSetReader = &defaultTermsReader{ref: ref}
		key, _, err := uploadTargetKey(sp.target)
		if err != nil {
			t.Fatal(err)
		}
		b.targets.byKey[key] = &sharedUploadTarget{clientDataSetID: ref.ClientDataSetID(), ref: &ref, refVisible: true, changed: make(chan struct{})}
		serviceReader := &fakeFWSSDataSetReader{info: new(*sp.reader.info)}
		first := mustNewService(t, Options{UploadBatcher: b})
		second := mustNewService(t, Options{UploadBatcher: b, FWSSDataSetReader: serviceReader})
		a := startDirectUpload(t.Context(), first, 'a', sp.target)
		synctest.Wait()
		c := startDirectUpload(t.Context(), second, 'b', sp.target)
		synctest.Wait()
		serviceReader.info.Payer = testProvider().Payee
		if err := b.Flush(t.Context()); !errors.Is(err, ErrDataSetCorrelationConflict) {
			t.Errorf("expected conflict at submission, got %v", err)
		}
		x, y := awaitPipeline(t, a), awaitPipeline(t, c)
		if x.err != nil || !x.result.Complete || !errors.Is(y.err, ErrDataSetCorrelationConflict) || len(sp.writes) != 1 || !sp.writes[0].piece.Equals(x.result.PieceCID) {
			t.Fatalf("first=%v second=%v writes=%d, want only first upload", x.err, y.err, len(sp.writes))
		}
	})
}

func loseCreateResponse(t *testing.T, svc *Service, sp *directUploadSP) {
	t.Helper()
	create := sp.client.createAndAddFn
	sp.client.createAndAddFn = func(ctx context.Context, payer common.Address, pieces []pdp.AddPieceInput, auth []byte) (*pdp.CreateDataSetResult, error) {
		if _, err := create(ctx, payer, pieces, auth); err != nil {
			return nil, err
		}
		return nil, io.ErrUnexpectedEOF
	}
	if _, err := tryDirectUpload(t.Context(), svc, sp.target, 'a'); !errors.Is(err, io.ErrUnexpectedEOF) || len(sp.writes) != 1 {
		t.Fatalf("expected one create with a lost response, got %d writes, %v", len(sp.writes), err)
	}
	sp.client.createAndAddFn = create
}

func TestUnknownCreateRequiresConsistentReaders(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		for _, tc := range []struct {
			name     string
			consumed bool
			otherErr error
			wantErr  error
		}{
			{"missing vs visible", false, nil, ErrDataSetCorrelationConflict},
			{"consumed vs visible", true, nil, ErrDataSetCorrelationConflict},
			{"consumed vs missing", true, warmstorage.ErrNotFound, ErrDataSetCorrelationConflict},
			{"unavailable reader", false, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				sp := newDirectUploadSP(t, 58)
				other := &fakeFWSSDataSetReader{}
				svc := sharedUploadService(t, mode, other)
				calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
				svc.costCalc = calc
				loseCreateResponse(t, svc, sp)
				id := sp.reader.info.ClientDataSetID
				sp.reader.findInfo, sp.reader.findErr = nil, warmstorage.ErrNotFound
				if tc.consumed {
					sp.reader.findErr = &fwssrecovery.ConsumedClientDataSetIDError{Payer: testPayer(), ID: id, Err: ErrDataSetCorrelationConflict}
				}
				other.findErr = tc.otherErr
				if tc.otherErr == nil {
					other.findInfo = sp.reader.info
				}
				opts := &PrepareOptions{Contexts: []StorageContext{sp.target}, PieceSizes: []uint64{127}}
				quote, err := svc.Prepare(t.Context(), opts)
				if quote != nil || !errors.Is(err, tc.wantErr) || len(calc.gotRefs) != 0 ||
					other.gotPayer != testPayer() || !other.gotClientDataSetID.Equal(id) {
					t.Fatalf("expected both readers to check %s before pricing, got %+v, %v", id, quote, err)
				}
				input := new(readCountingReader)
				_, err = svc.UploadToContexts(t.Context(), input, opts.Contexts, nil)
				if !errors.Is(err, tc.wantErr) || input.reads != 0 || len(sp.writes) != 1 {
					t.Fatalf("expected rejection before store, got %v, reads=%d writes=%d", err, input.reads, len(sp.writes))
				}

				other.findInfo, other.findErr = nil, sp.reader.findErr
				quote, err = svc.Prepare(t.Context(), opts)
				if err != nil || quote == nil || len(calc.gotRefs) != 1 || !calc.gotRefs[0].IsNewDataSet {
					t.Fatalf("expected a new data set quote after agreement, got %+v, %v", quote, err)
				}
				data := bytes.NewReader(bytes.Repeat([]byte{'b'}, 127))
				_, err = svc.UploadToContexts(t.Context(), data, opts.Contexts, &UploadToContextsOptions{
					OnStored: func(types.BigInt, cid.Cid) { other.findInfo, other.findErr = sp.reader.info, nil },
				})
				if !errors.Is(err, ErrDataSetCorrelationConflict) || data.Len() != 0 || len(sp.writes) != 1 {
					t.Fatalf("expected conflict after store and before submission, got %v, writes=%d", err, len(sp.writes))
				}

				other.findInfo, other.findErr = nil, sp.reader.findErr
				sp.upload(t, svc, sp.target, 'c', true)
				if !other.gotClientDataSetID.Equal(id) || id.Equal(sp.reader.info.ClientDataSetID) == tc.consumed {
					t.Fatalf("original ID=%s lookup=%s signed=%s consumed=%t", id, other.gotClientDataSetID, sp.reader.info.ClientDataSetID, tc.consumed)
				}
			})
		}
	}
}

func TestRejectedLookupStaysLocalToUpload(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		t.Run(mode, func(t *testing.T) {
			sp := newDirectUploadSP(t, 58)
			reader := &fakeFWSSDataSetReader{}
			svc := sharedUploadService(t, mode, reader)
			loseCreateResponse(t, svc, sp)
			reader.findErr = warmstorage.ErrNotFound
			var stored bool
			original := *sp.reader.info
			sp.reader.findInfo, sp.reader.findErr = nil, warmstorage.ErrNotFound
			_, err := svc.UploadToContexts(t.Context(), bytes.NewReader(bytes.Repeat([]byte{'b'}, 127)), []StorageContext{sp.target}, &UploadToContextsOptions{OnStored: func(types.BigInt, cid.Cid) {
				stored = true
				sp.reader.info.DataSetID = testID(56)
				sp.reader.findInfo, sp.reader.findErr = sp.reader.info, nil
				setConflictingUploadRecords(sp, reader, "payer")
			}})
			if !stored || !errors.Is(err, ErrDataSetCorrelationConflict) || len(sp.writes) != 1 {
				t.Fatalf("expected a conflict before submission, got %v", err)
			}
			*sp.reader.info = original
			reader.info = sp.reader.info
			sp.upload(t, svc, sp.target, 'c', false)
		})
	}
}

func TestBatchWindowWithCustomValidator(t *testing.T) {
	type valueValidator struct {
		DataSetValidator
		threshold float64
	}
	type sliceValidator struct {
		DataSetValidator
		options []byte
	}
	for _, validator := range []DataSetValidator{
		valueValidator{&fakeDataSetValidator{}, math.NaN()},
		sliceValidator{&fakeDataSetValidator{}, []byte{1}},
	} {
		synctest.Test(t, func(t *testing.T) {
			sp := newDirectUploadSP(t, 58)
			sp.target.core.dataSetValidator = validator
			svc := sharedUploadService(t, "batched", nil)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			out := <-startDirectUpload(ctx, svc, 'a', sp.target)
			if out.err != nil || !out.result.Complete || len(sp.writes) != 1 {
				t.Fatalf("window with %T did not submit: %v", validator, out.err)
			}
		})
	}
}
