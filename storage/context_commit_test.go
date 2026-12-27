package storage

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	ityped "github.com/strahe/synapse-go/internal/typeddata"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestAddCommitLifecycleCanResumeFromStatusURL(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	secondInfo, err := piece.CalculateFromBytes(bytes.Repeat([]byte("rho"), 128))
	if err != nil {
		t.Fatal(err)
	}
	secondPieceCID := secondInfo.CIDv2
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	originalTx := common.HexToHash("0x11")
	confirmedTx := common.HexToHash("0x22")
	externalExtraData := []byte{0x01, 0x02, 0x03}
	addCalls := 0
	statusCalls := 0
	callbackCalls := 0
	var callbackSubmission CommitSubmission

	client := &fakePDPProviderClient{
		addPiecesFn: func(_ context.Context, dataSetID types.BigInt, pieces []pdp.AddPieceInput, extraData []byte) (*pdp.AddPiecesResult, error) {
			addCalls++
			if !dataSetID.Equal(ref.DataSetID()) {
				t.Fatalf("dataSetID=%s", dataSetID)
			}
			if len(pieces) != 2 || pieces[0].PieceCID != pieceCID || pieces[1].PieceCID != secondPieceCID {
				t.Fatalf("pieces=%+v", pieces)
			}
			if !bytes.Equal(extraData, externalExtraData) {
				t.Fatalf("extraData=%x", extraData)
			}
			extraData[0] = 0xff
			return &pdp.AddPiecesResult{
				TxHash:    originalTx,
				StatusURL: "https://sp.example.com/status/add",
			}, nil
		},
		getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			statusCalls++
			if statusCalls == 1 {
				return &pdp.AddPiecesStatus{
					TxHash:    originalTx,
					TxStatus:  "pending",
					DataSetID: ref.DataSetID(),
				}, nil
			}
			return &pdp.AddPiecesStatus{
				TxHash:            originalTx,
				ConfirmedTxHash:   confirmedTx,
				TxStatus:          "confirmed",
				DataSetID:         ref.DataSetID(),
				PieceCount:        2,
				AddMessageOK:      new(true),
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(8), types.NewBigInt(9)},
			}, nil
		},
	}

	ctx, err := newDataSetContext(testProvider(), client, nil, ref, WithFWSSDataSetReader(defaultTermsReader{ref: ref}))
	if err != nil {
		t.Fatal(err)
	}
	pieces := []PieceInput{{PieceCID: pieceCID}, {PieceCID: secondPieceCID}}
	submission, err := ctx.SubmitCommit(context.Background(), CommitRequest{
		Pieces:    pieces,
		ExtraData: externalExtraData,
		OnSubmitted: func(got CommitSubmission) {
			callbackCalls++
			callbackSubmission = copyCommitSubmission(got)
			if got.TransactionID != originalTx.Hex() || got.Kind != CommitKindAddPieces || got.DataSet == nil || !got.DataSet.Equal(ref) {
				t.Fatalf("callback submission=%+v", got)
			}
			got.PieceCIDs[0] = cid.Undef
			*got.DataSet = testDataSetRef(types.NewBigInt(99), types.NewBigInt(100))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if addCalls != 1 || callbackCalls != 1 {
		t.Fatalf("addCalls=%d callbackCalls=%d", addCalls, callbackCalls)
	}
	if !bytes.Equal(externalExtraData, []byte{0x01, 0x02, 0x03}) {
		t.Fatalf("caller extraData mutated: %x", externalExtraData)
	}
	pieces[0].PieceCID = cid.Undef
	if submission.PieceCIDs[0] != pieceCID || submission.PieceCIDs[1] != secondPieceCID {
		t.Fatalf("submission piece order changed: %v", submission.PieceCIDs)
	}
	if submission.DataSet == nil || !submission.DataSet.Equal(ref) {
		t.Fatalf("callback mutated returned data set: %+v", submission.DataSet)
	}
	if callbackSubmission.TransactionID != submission.TransactionID || callbackSubmission.DataSet == nil || !callbackSubmission.DataSet.Equal(ref) {
		t.Fatalf("callback submission=%+v", callbackSubmission)
	}
	if submission.Identity != (ContextIdentity{}) {
		t.Fatalf("identity=%+v want exact zero receiver identity", submission.Identity)
	}

	validator := &fakeDataSetValidator{}
	fresh, err := newDataSetContext(testProvider(), client, nil, ref, WithDataSetValidator(validator))
	if err != nil {
		t.Fatal(err)
	}
	pending, err := fresh.GetCommitStatus(context.Background(), submission.StatusURL)
	if err != nil {
		t.Fatal(err)
	}
	if pending.State != CommitStatePending || pending.DataSet == nil || !pending.DataSet.Equal(ref) {
		t.Fatalf("pending=%+v", pending)
	}
	if statusCalls != 1 {
		t.Fatalf("one-shot status calls=%d want 1", statusCalls)
	}

	confirmed, err := fresh.GetCommitStatus(context.Background(), submission.StatusURL)
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.State != CommitStateConfirmed || confirmed.ConfirmedTransactionID != confirmedTx.Hex() {
		t.Fatalf("confirmed=%+v", confirmed)
	}
	result, err := fresh.WaitForCommit(context.Background(), submission.StatusURL)
	if err != nil {
		t.Fatal(err)
	}
	if result.TransactionID != originalTx.Hex() ||
		result.ConfirmedTransactionID != confirmedTx.Hex() ||
		!result.DataSet.Equal(ref) ||
		result.IsNewDataSet ||
		len(result.PieceIDs) != 2 {
		t.Fatalf("result=%+v", result)
	}
	if addCalls != 1 {
		t.Fatalf("resuming submitted commit performed %d submissions", addCalls)
	}
	if len(validator.calls) != 0 {
		t.Fatalf("status recovery called data-set validator %d times", len(validator.calls))
	}
}

func TestSynchronousCommitRejectsConfirmedPieceCountMismatch(t *testing.T) {
	firstPieceCID := mustPieceInfo(t).CIDv2
	secondInfo, err := piece.CalculateFromBytes(bytes.Repeat([]byte("count-mismatch"), 32))
	if err != nil {
		t.Fatal(err)
	}
	pieces := []PieceInput{{PieceCID: firstPieceCID}, {PieceCID: secondInfo.CIDv2}}
	originalTx := common.HexToHash("0x31")
	dataSetID := types.NewBigInt(42)
	confirmedPieceIDs := []types.BigInt{types.NewBigInt(8)}

	t.Run("add pieces", func(t *testing.T) {
		ref := testDataSetRef(dataSetID, types.NewBigInt(7))
		client := &fakePDPProviderClient{
			addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
				return &pdp.AddPiecesResult{TxHash: originalTx, StatusURL: "https://sp.example.com/status/add"}, nil
			},
			getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
				return &pdp.AddPiecesStatus{
					TxHash:            originalTx,
					TxStatus:          "confirmed",
					DataSetID:         dataSetID,
					PieceCount:        1,
					AddMessageOK:      new(true),
					PiecesAdded:       true,
					ConfirmedPieceIDs: confirmedPieceIDs,
				}, nil
			},
		}
		ctx, err := newDataSetContext(testProvider(), client, nil, ref, WithFWSSDataSetReader(defaultTermsReader{ref: ref}))
		if err != nil {
			t.Fatal(err)
		}
		result, err := ctx.Commit(context.Background(), CommitRequest{Pieces: pieces, ExtraData: []byte{1}})
		if result != nil || !errors.Is(err, pdp.ErrInvalidStatus) {
			t.Fatalf("result=%+v error=%v want ErrInvalidStatus", result, err)
		}
	})

	t.Run("create and add", func(t *testing.T) {
		client := &fakePDPProviderClient{
			createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
				return &pdp.CreateDataSetResult{TxHash: originalTx, StatusURL: "https://sp.example.com/status/create"}, nil
			},
			getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
				createdDataSetID := dataSetID.Copy()
				return &pdp.CreateAndAddPiecesStatus{
					Create: &pdp.CreateDataSetStatus{
						CreateMessageHash: originalTx,
						TxStatus:          "confirmed",
						DataSetCreated:    true,
						OK:                new(true),
						DataSetID:         &createdDataSetID,
					},
					Add: &pdp.AddPiecesStatus{
						TxHash:            originalTx,
						TxStatus:          "confirmed",
						DataSetID:         dataSetID,
						PieceCount:        1,
						AddMessageOK:      new(true),
						PiecesAdded:       true,
						ConfirmedPieceIDs: confirmedPieceIDs,
					},
				}, nil
			},
		}
		result, err := mustWritableProviderContext(t, client).CreateAndAdd(context.Background(), CreateAndAddRequest{Pieces: pieces})
		if result != nil || !errors.Is(err, pdp.ErrInvalidStatus) {
			t.Fatalf("result=%+v error=%v want ErrInvalidStatus", result, err)
		}
	})
}

func TestURLOnlyCommitRecoveryAcceptsSelfConsistentPieceCount(t *testing.T) {
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	originalTx := common.HexToHash("0x32")
	client := &fakePDPProviderClient{
		getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:            originalTx,
				TxStatus:          "confirmed",
				DataSetID:         ref.DataSetID(),
				PieceCount:        1,
				AddMessageOK:      new(true),
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(8)},
			}, nil
		},
	}
	ctx, err := newDataSetContext(testProvider(), client, nil, ref)
	if err != nil {
		t.Fatal(err)
	}
	result, err := ctx.WaitForCommit(context.Background(), "https://sp.example.com/status/add")
	if err != nil || len(result.PieceIDs) != 1 {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

func TestContextRejectsOversizedExternalPayloadBeforeProviderCall(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	providerCalls := 0
	fromCalls := 0
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			providerCalls++
			return nil, errors.New("unexpected AddPieces")
		},
		waitForPullFn: func(context.Context, pdp.PullRequest) (*pdp.PullResult, error) {
			providerCalls++
			return nil, errors.New("unexpected WaitForPullComplete")
		},
	}
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	ctx := mustDataSetContext(t, client, ref, WithFWSSDataSetReader(defaultTermsReader{ref: ref}))
	extraData := make([]byte, pdp.MaxAddPiecesMessageSize)

	_, err := ctx.SubmitCommit(context.Background(), CommitRequest{
		Pieces:    []PieceInput{{PieceCID: pieceCID}},
		ExtraData: extraData,
	})
	assertAddPiecesMessageTooLarge(t, err)
	_, err = ctx.Pull(context.Background(), PullRequest{
		Pieces: []cid.Cid{pieceCID},
		From: func(cid.Cid) string {
			fromCalls++
			return "https://source.example.com/piece"
		},
		ExtraData: extraData,
	})
	assertAddPiecesMessageTooLarge(t, err)
	if fromCalls != 0 {
		t.Fatalf("source resolver calls=%d want 0", fromCalls)
	}
	if providerCalls != 0 {
		t.Fatalf("provider calls=%d want 0", providerCalls)
	}
}

func assertAddPiecesMessageTooLarge(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrInvalidArgument) || !errors.Is(err, pdp.ErrAddPiecesMessageTooLarge) {
		t.Fatalf("error=%v want ErrInvalidArgument and ErrAddPiecesMessageTooLarge", err)
	}
	var sizeError *pdp.AddPiecesMessageTooLargeError
	if !errors.As(err, &sizeError) || sizeError.Size <= sizeError.Max {
		t.Fatalf("error=%v sizeError=%+v", err, sizeError)
	}
}

func TestSubmitCommitRejectsDuplicatePieceCIDBeforeDependencies(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	addCalls := 0
	createCalls := 0
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			addCalls++
			return nil, errors.New("unexpected add")
		},
		createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
			createCalls++
			return nil, errors.New("unexpected create")
		},
	}
	dataSetContext, err := newDataSetContext(testProvider(), client, nil, ref)
	if err != nil {
		t.Fatal(err)
	}
	providerContext, err := newProviderContext(testProvider(), client, nil)
	if err != nil {
		t.Fatal(err)
	}

	for name, submit := range map[string]func() error{
		"add": func() error {
			_, err := dataSetContext.SubmitCommit(context.Background(), CommitRequest{
				Pieces:    []PieceInput{{PieceCID: pieceCID}, {PieceCID: pieceCID}},
				ExtraData: []byte{1},
			})
			return err
		},
		"create and add": func() error {
			_, err := providerContext.SubmitCreateAndAdd(context.Background(), CreateAndAddRequest{
				Pieces: []PieceInput{{PieceCID: pieceCID}, {PieceCID: pieceCID}},
			})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := submit(); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "duplicate pieceCID") {
				t.Fatalf("error=%v want duplicate ErrInvalidArgument", err)
			}
		})
	}
	if addCalls != 0 || createCalls != 0 {
		t.Fatalf("addCalls=%d createCalls=%d", addCalls, createCalls)
	}
}

type restrictedCommitReader struct {
	defaultTermsReader
	snapshots int
}

func (*restrictedCommitReader) GetDataSet(context.Context, types.BigInt) (*warmstorage.DataSetInfo, error) {
	return nil, errors.New("unexpected separate data set lookup")
}

func (r *restrictedCommitReader) GetDataSetWithMetadata(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	r.snapshots++
	info, md, err := r.defaultTermsReader.GetDataSetWithMetadata(ctx, id)
	md["read"] = "restricted"
	return info, md, err
}

func TestSubmitCommitRejectsSnapshotModeConflictBeforeSigning(t *testing.T) {
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	reader := &restrictedCommitReader{defaultTermsReader: defaultTermsReader{ref: ref}}
	signer := &trackingStorageSigner{inner: mustTestSigner(t)}
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			t.Fatal("submitted a conflicting commit")
			return nil, nil
		},
	}
	target, err := newDataSetContext(testProvider(), client, signer, ref,
		WithPayer(testPayer()), WithRecordKeeper(testRecordKeeper()), WithChainID(types.ChainID(314159)),
		WithFWSSDataSetReader(reader), WithReadMode(ReadPublic))
	if err != nil {
		t.Fatal(err)
	}
	pieces := []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}}
	signed, err := target.PresignForCommit(t.Context(), pieces)
	if err != nil || reader.snapshots != 0 || signer.calls != 1 {
		t.Fatalf("offline presign: error=%v snapshots=%d signatures=%d", err, reader.snapshots, signer.calls)
	}
	for i, extra := range [][]byte{nil, signed} {
		result, err := target.SubmitCommit(t.Context(), CommitRequest{Pieces: pieces, ExtraData: extra})
		if result != nil || !errors.Is(err, ErrInvalidArgument) || reader.snapshots != i+1 || signer.calls != 1 {
			t.Fatalf("commit %d: result=%v error=%v snapshots=%d signatures=%d", i, result, err, reader.snapshots, signer.calls)
		}
	}
}

func TestCreateAndAddExternalExtraDataExtractsIdentityBeforeNetwork(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	clientDataSetID := types.NewBigInt(0)
	createPayload, err := encodeCreateDataSetExtraData(
		testPayer(),
		clientDataSetID.Big(),
		nil,
		make([]byte, 65),
	)
	if err != nil {
		t.Fatal(err)
	}
	addPayload, err := encodeAddPiecesExtraData(
		big.NewInt(1),
		[][]ityped.MetadataEntry{{}},
		make([]byte, 65),
	)
	if err != nil {
		t.Fatal(err)
	}
	extraData, err := encodeCreateAndAddExtraData(createPayload, addPayload)
	if err != nil {
		t.Fatal(err)
	}

	originalTx := common.HexToHash("0x33")
	createCalls := 0
	client := &fakePDPProviderClient{
		createAndAddFn: func(_ context.Context, _ common.Address, _ []pdp.AddPieceInput, got []byte) (*pdp.CreateDataSetResult, error) {
			createCalls++
			if !bytes.Equal(got, extraData) {
				t.Fatalf("extraData changed: %x", got)
			}
			return &pdp.CreateDataSetResult{
				TxHash:    originalTx,
				StatusURL: "https://sp.example.com/status/create",
			}, nil
		},
	}
	ctx := mustWritableProviderContext(t, client)
	submission, err := ctx.SubmitCreateAndAdd(context.Background(), CreateAndAddRequest{
		Pieces:          []PieceInput{{PieceCID: pieceCID}},
		ExtraData:       extraData,
		ClientDataSetID: &clientDataSetID,
		OnSubmitted: func(got CommitSubmission) {
			if got.ClientDataSetID == nil {
				t.Fatal("callback client data-set ID is nil")
			}
			*got.ClientDataSetID = types.NewBigInt(99)
			if got.Nonce == nil {
				t.Fatal("callback nonce is nil")
			}
			*got.Nonce = types.NewBigInt(99)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if submission.ClientDataSetID == nil || !submission.ClientDataSetID.IsZero() {
		t.Fatalf("clientDataSetID=%v want explicit zero", submission.ClientDataSetID)
	}
	if submission.Nonce == nil || !submission.Nonce.Equal(types.NewBigInt(1)) {
		t.Fatalf("nonce=%v want 1 from the submitted extraData", submission.Nonce)
	}
	if submission.DataSet != nil || submission.Kind != CommitKindCreateAndAdd {
		t.Fatalf("submission=%+v", submission)
	}

	conflictingClientDataSetID := types.NewBigInt(1)
	_, err = ctx.SubmitCreateAndAdd(context.Background(), CreateAndAddRequest{
		Pieces:          []PieceInput{{PieceCID: pieceCID}},
		ExtraData:       extraData,
		ClientDataSetID: &conflictingClientDataSetID,
	})
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("clientDataSetID mismatch error=%v", err)
	}
	if createCalls != 1 {
		t.Fatalf("clientDataSetID mismatch reached network: createCalls=%d", createCalls)
	}

	mismatched := mustWritableProviderContext(t, client, WithPayer(common.HexToAddress("0x9999")))
	_, err = mismatched.SubmitCreateAndAdd(context.Background(), CreateAndAddRequest{
		Pieces:    []PieceInput{{PieceCID: pieceCID}},
		ExtraData: extraData,
	})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("payer mismatch error=%v", err)
	}
	if createCalls != 1 {
		t.Fatalf("payer mismatch reached network: createCalls=%d", createCalls)
	}
}

func TestCreateAndAddExternalStorageTermsAndMetadata(t *testing.T) {
	pieces := []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}}
	addPayload, err := encodeAddPiecesExtraData(big.NewInt(1), nil, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	defaultTerms := common.Hash{}
	for _, tc := range []struct {
		name    string
		withCDN bool
		keys    []string
		values  []string
		terms   *common.Hash
		wantErr error
	}{
		{"legacy CDN", true, []string{"withCDN"}, []string{""}, nil, nil},
		{"default terms", false, []string{"app"}, []string{"test"}, &defaultTerms, nil},
		{"default terms CDN", true, []string{"app", "withCDN"}, []string{"test", ""}, &defaultTerms, nil},
		{"custom terms", false, nil, nil, &common.Hash{1}, ErrUnsupportedStorageTerms},
		{"unexpected marker", false, []string{"withCDN"}, []string{""}, nil, ErrInvalidArgument},
		{"missing marker", true, nil, nil, &defaultTerms, ErrInvalidArgument},
		{"non-empty marker", true, []string{"withCDN"}, []string{"false"}, nil, ErrInvalidArgument},
		{"duplicate marker", true, []string{"withCDN", "withCDN"}, []string{"", ""}, &defaultTerms, ErrInvalidArgument},
		{"mismatched metadata", true, []string{"withCDN"}, nil, nil, ErrInvalidArgument},
		{"public CDN", true, []string{"read", "withCDN"}, []string{" Public ", ""}, &defaultTerms, nil},
		{"empty read", false, []string{"read"}, []string{""}, nil, nil},
		{"invalid read", false, []string{"read"}, []string{"private"}, nil, ErrInvalidArgument},
		{"public with dotted I", false, []string{"read"}, []string{"PUBL\u0130C"}, nil, ErrInvalidArgument},
		{"duplicate read", false, []string{"read", "read"}, []string{"", "public"}, &defaultTerms, ErrInvalidArgument},
		{"restricted on public", false, []string{"read"}, []string{"restricted"}, nil, ErrInvalidArgument},
		{"restricted with CDN", true, []string{"withCDN", "read"}, []string{"", "restricted"}, &defaultTerms, ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := createDataSetArgs
			fields := []any{testPayer(), big.NewInt(17), tc.keys, tc.values, make([]byte, 65)}
			if tc.terms != nil {
				args = createDataSetWithTermsArgs
				fields = append(fields, *tc.terms)
			}
			createPayload, err := args.Pack(fields...)
			if err != nil {
				t.Fatal(err)
			}
			extraData, err := encodeCreateAndAddExtraData(createPayload, addPayload)
			if err != nil {
				t.Fatal(err)
			}
			checkProviderPullAuthorization(t, pieces[0].PieceCID, extraData, tc.withCDN, tc.wantErr)
			original := bytes.Clone(extraData)
			var sent []byte
			client := &fakePDPProviderClient{
				createAndAddFn: func(_ context.Context, _ common.Address, _ []pdp.AddPieceInput, got []byte) (*pdp.CreateDataSetResult, error) {
					sent = got
					return &pdp.CreateDataSetResult{TxHash: common.HexToHash("0x33"), StatusURL: "https://sp.example.com/status/create"}, nil
				},
			}
			provider := mustWritableProviderContext(t, client, WithCDN(tc.withCDN))
			result, err := provider.SubmitCreateAndAdd(t.Context(), CreateAndAddRequest{Pieces: pieces, ExtraData: extraData})
			if !errors.Is(err, tc.wantErr) || !bytes.Equal(original, extraData) {
				t.Fatalf("error=%v want %v, payload changed=%t", err, tc.wantErr, !bytes.Equal(original, extraData))
			}
			if tc.wantErr != nil {
				if result != nil || sent != nil {
					t.Fatal("submitted invalid create-and-add payload")
				}
			} else if result == nil || !bytes.Equal(original, sent) || result.ClientDataSetID == nil || !result.ClientDataSetID.Equal(types.NewBigInt(17)) {
				t.Fatal("create-and-add payload or client data set ID changed")
			}
		})
	}
}

func TestRestrictedCreateAndAddRequiresMatchingSignedMode(t *testing.T) {
	add, err := encodeAddPiecesExtraData(big.NewInt(1), nil, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		keys    []string
		values  []string
		wantErr error
	}{
		{"restricted", []string{"read"}, []string{" Restricted "}, nil},
		{"restricted with dotted I", []string{"read"}, []string{"RESTR\u0130CTED"}, ErrInvalidArgument},
		{"public", []string{"read"}, []string{"public"}, ErrInvalidArgument},
		{"missing", nil, nil, ErrInvalidArgument},
		{"conflicting", []string{"read", "read"}, []string{"public", "restricted"}, ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			create, err := createDataSetArgs.Pack(testPayer(), big.NewInt(17), tc.keys, tc.values, make([]byte, 65))
			if err != nil {
				t.Fatal(err)
			}
			extra, err := encodeCreateAndAddExtraData(create, add)
			if err != nil {
				t.Fatal(err)
			}
			_, err = decodeCreateAndAddIdentity("test", extra, testPayer(), false, ReadRestricted)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error=%v want %v", err, tc.wantErr)
			}
		})
	}
}

func TestCreateAndAddRejectsUnknownABIHead(t *testing.T) {
	createPayload, err := mustABIArguments("address", "uint256", "string[]", "string[]", "bytes", "bytes32", "bytes32").Pack(
		testPayer(), big.NewInt(17), []string{}, []string{}, make([]byte, 65), common.Hash{}, common.Hash{},
	)
	if err != nil {
		t.Fatal(err)
	}
	addPayload, err := encodeAddPiecesExtraData(big.NewInt(1), nil, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	extraData, err := encodeCreateAndAddExtraData(createPayload, addPayload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCreateAndAddIdentity("test", extraData, testPayer(), false, ReadPublic); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("error=%v want ErrInvalidArgument", err)
	}
	checkProviderPullAuthorization(t, mustPieceInfo(t).CIDv2, extraData, false, ErrInvalidArgument)
}

func TestDataSetContextSubmitCommitRejectsClientDataSetIDBeforeNetwork(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	clientDataSetID := types.NewBigInt(7)
	addCalls := 0
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			addCalls++
			return nil, errors.New("unexpected add")
		},
	}
	ctx := mustWritableDataSetContext(
		t,
		client,
		testDataSetRef(types.NewBigInt(42), types.NewBigInt(9)),
	)

	_, err := ctx.submitCommit(context.Background(), commitRequest{
		CommitRequest: CommitRequest{
			Pieces:    []PieceInput{{PieceCID: pieceCID}},
			ExtraData: []byte{1},
		},
		clientDataSetID: &clientDataSetID,
	})
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "only valid when creating") {
		t.Fatalf("error=%v want ClientDataSetID ErrInvalidArgument", err)
	}
	if addCalls != 0 {
		t.Fatalf("addCalls=%d want 0", addCalls)
	}
}

func TestCreateAndAddStatusHidesDataSetUntilOverallConfirmation(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	originalTx := common.HexToHash("0x44")
	confirmedTx := common.HexToHash("0x45")
	dataSetID := types.NewBigInt(77)
	statusCalls := 0
	client := &fakePDPProviderClient{
		createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
			return &pdp.CreateDataSetResult{TxHash: originalTx, StatusURL: "https://sp.example.com/status/create"}, nil
		},
		getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
			statusCalls++
			created := &pdp.CreateDataSetStatus{
				CreateMessageHash: originalTx,
				ConfirmedTxHash:   confirmedTx,
				TxStatus:          "confirmed",
				DataSetCreated:    true,
				OK:                new(true),
				DataSetID:         copyBigIntPtr(&dataSetID),
			}
			add := &pdp.AddPiecesStatus{
				TxHash:          originalTx,
				ConfirmedTxHash: confirmedTx,
				TxStatus:        "confirmed",
				DataSetID:       dataSetID,
				PieceCount:      1,
				AddMessageOK:    new(true),
			}
			if statusCalls > 1 {
				add.PiecesAdded = true
				add.ConfirmedPieceIDs = []types.BigInt{types.NewBigInt(8)}
			}
			return &pdp.CreateAndAddPiecesStatus{Create: created, Add: add}, nil
		},
	}
	ctx := mustWritableProviderContext(t, client)
	submission, err := ctx.SubmitCreateAndAdd(context.Background(), CreateAndAddRequest{
		Pieces: []PieceInput{{PieceCID: pieceCID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := ctx.GetCreateAndAddStatus(context.Background(), submission.StatusURL, *submission.ClientDataSetID)
	if err != nil {
		t.Fatal(err)
	}
	if pending.State != CommitStatePending || pending.DataSet != nil {
		t.Fatalf("pending exposed data set: %+v", pending)
	}
	result, err := ctx.WaitForCreateAndAdd(context.Background(), submission.StatusURL, *submission.ClientDataSetID)
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsNewDataSet ||
		!result.DataSet.DataSetID().Equal(dataSetID) ||
		result.ConfirmedTransactionID != confirmedTx.Hex() {
		t.Fatalf("result=%+v", result)
	}
	if _, ok := ctx.DataSetRef(); ok {
		t.Fatal("ProviderContext was retargeted")
	}
}

func TestWaitForCommitReturnsTypedRejectionWithDefensiveSnapshots(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	originalTx := common.HexToHash("0x55")
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			return &pdp.AddPiecesResult{TxHash: originalTx, StatusURL: "https://sp.example.com/status/rejected?token=secret"}, nil
		},
		getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:       originalTx,
				TxStatus:     "failed",
				DataSetID:    ref.DataSetID(),
				PieceCount:   0,
				AddMessageOK: new(false),
			}, pdp.ErrTxRejected
		},
	}
	ctx, err := newDataSetContext(testProvider(), client, nil, ref, WithFWSSDataSetReader(defaultTermsReader{ref: ref}))
	if err != nil {
		t.Fatal(err)
	}
	submission, err := ctx.SubmitCommit(context.Background(), CommitRequest{
		Pieces:    []PieceInput{{PieceCID: pieceCID}},
		ExtraData: []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	status, err := ctx.GetCommitStatus(context.Background(), submission.StatusURL)
	if err != nil || status.State != CommitStateRejected || status.DataSet == nil || !status.DataSet.Equal(ref) {
		t.Fatalf("status=%+v error=%v", status, err)
	}
	_, err = ctx.WaitForCommit(context.Background(), submission.StatusURL)
	if !errors.Is(err, pdp.ErrTxRejected) {
		t.Fatalf("error=%v want ErrTxRejected", err)
	}
	var rejected *CommitRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("error type=%T", err)
	}
	if strings.Contains(rejected.Error(), submission.StatusURL) || strings.Contains(rejected.Error(), "secret") {
		t.Fatalf("rejection error leaked status URL: %v", rejected)
	}
	*status.DataSet = testDataSetRef(types.NewBigInt(99), types.NewBigInt(100))
	if !rejected.ProviderID.Equal(testProvider().ID) || rejected.Status.DataSet == nil || !rejected.Status.DataSet.Equal(ref) {
		t.Fatalf("rejection snapshots were not copied: %+v", rejected)
	}
}

func TestRejectedCommitDoesNotRequireOriginalPieceCount(t *testing.T) {
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	originalTx := common.HexToHash("0x58")
	client := &fakePDPProviderClient{
		getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:       originalTx,
				TxStatus:     "failed",
				DataSetID:    ref.DataSetID(),
				PieceCount:   2,
				AddMessageOK: new(false),
			}, pdp.ErrTxRejected
		},
	}
	ctx, err := newDataSetContext(testProvider(), client, nil, ref)
	if err != nil {
		t.Fatal(err)
	}
	status, err := ctx.GetCommitStatus(context.Background(), "https://sp.example.com/status/rejected")
	if err != nil || status.State != CommitStateRejected {
		t.Fatalf("status=%+v error=%v", status, err)
	}
}

func TestWaitForCommitTreatsReorgedSuccessSnapshotAsRejected(t *testing.T) {
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	originalTx := common.HexToHash("0x59")
	client := &fakePDPProviderClient{
		getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:       originalTx,
				TxStatus:     "reorged",
				DataSetID:    ref.DataSetID(),
				PieceCount:   1,
				AddMessageOK: new(true),
				PiecesAdded:  true,
			}, pdp.ErrTxRejected
		},
	}
	ctx, err := newDataSetContext(testProvider(), client, nil, ref)
	if err != nil {
		t.Fatal(err)
	}
	statusURL := "https://sp.example.com/status/reorged"
	status, err := ctx.GetCommitStatus(context.Background(), statusURL)
	if err != nil || status.State != CommitStateRejected || len(status.PieceIDs) != 0 {
		t.Fatalf("status=%+v error=%v", status, err)
	}
	_, err = ctx.WaitForCommit(context.Background(), statusURL)
	var rejected *CommitRejectedError
	if !errors.As(err, &rejected) || !errors.Is(err, pdp.ErrTxRejected) {
		t.Fatalf("error=%v want CommitRejectedError", err)
	}
}

func TestWaitForCreateAndAddTreatsAddReorgedSuccessSnapshotAsRejected(t *testing.T) {
	originalTx := common.HexToHash("0x5a")
	dataSetID := types.NewBigInt(42)
	clientDataSetID := types.NewBigInt(7)
	client := &fakePDPProviderClient{
		getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
			createdDataSetID := dataSetID.Copy()
			return &pdp.CreateAndAddPiecesStatus{
				Create: &pdp.CreateDataSetStatus{
					CreateMessageHash: originalTx,
					TxStatus:          "confirmed",
					DataSetCreated:    true,
					OK:                new(true),
					DataSetID:         &createdDataSetID,
				},
				Add: &pdp.AddPiecesStatus{
					TxHash:       originalTx,
					TxStatus:     "reorged",
					DataSetID:    dataSetID,
					PieceCount:   1,
					AddMessageOK: new(true),
					PiecesAdded:  true,
				},
			}, pdp.ErrTxRejected
		},
	}
	ctx := mustWritableProviderContext(t, client)
	statusURL := "https://sp.example.com/status/create"
	status, err := ctx.GetCreateAndAddStatus(context.Background(), statusURL, clientDataSetID)
	if err != nil || status.State != CommitStateRejected || len(status.PieceIDs) != 0 {
		t.Fatalf("status=%+v error=%v", status, err)
	}
	_, err = ctx.WaitForCreateAndAdd(context.Background(), statusURL, clientDataSetID)
	var rejected *CommitRejectedError
	if !errors.As(err, &rejected) || !errors.Is(err, pdp.ErrTxRejected) {
		t.Fatalf("error=%v want CommitRejectedError", err)
	}
}

func TestCreateStageRejectionDoesNotRequireAddSnapshot(t *testing.T) {
	originalTx := common.HexToHash("0x56")
	clientDataSetID := types.NewBigInt(0)
	client := &fakePDPProviderClient{
		getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
			return &pdp.CreateAndAddPiecesStatus{
				Create: &pdp.CreateDataSetStatus{
					CreateMessageHash: originalTx,
					TxStatus:          "failed",
					OK:                new(false),
				},
			}, pdp.ErrTxRejected
		},
	}
	ctx := mustWritableProviderContext(t, client)
	statusURL := "https://sp.example.com/status/create"
	status, err := ctx.GetCreateAndAddStatus(context.Background(), statusURL, clientDataSetID)
	if err != nil || status.State != CommitStateRejected || status.DataSet != nil {
		t.Fatalf("status=%+v error=%v", status, err)
	}
	_, err = ctx.WaitForCreateAndAdd(context.Background(), statusURL, clientDataSetID)
	var rejected *CommitRejectedError
	if !errors.As(err, &rejected) || !errors.Is(err, pdp.ErrTxRejected) {
		t.Fatalf("error=%v", err)
	}
}

func TestWaitForCommitCanResumeAfterCancellationWithoutResubmitting(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	originalTx := common.HexToHash("0x66")
	submissions := 0
	confirmed := false
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			submissions++
			return &pdp.AddPiecesResult{TxHash: originalTx, StatusURL: "https://sp.example.com/status/add"}, nil
		},
		getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			status := &pdp.AddPiecesStatus{TxHash: originalTx, DataSetID: ref.DataSetID()}
			if confirmed {
				status.TxStatus = "confirmed"
				status.PieceCount = 1
				status.AddMessageOK = new(true)
				status.PiecesAdded = true
				status.ConfirmedPieceIDs = []types.BigInt{types.NewBigInt(9)}
			} else {
				status.TxStatus = "pending"
			}
			return status, nil
		},
	}
	ctx, err := newDataSetContext(testProvider(), client, nil, ref, WithFWSSDataSetReader(defaultTermsReader{ref: ref}))
	if err != nil {
		t.Fatal(err)
	}
	submission, err := ctx.SubmitCommit(context.Background(), CommitRequest{
		Pieces:    []PieceInput{{PieceCID: pieceCID}},
		ExtraData: []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ctx.WaitForCommit(cancelled, submission.StatusURL); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait error=%v", err)
	}
	confirmed = true
	result, err := ctx.WaitForCommit(context.Background(), submission.StatusURL)
	if err != nil {
		t.Fatal(err)
	}
	if submissions != 1 || !result.DataSet.Equal(ref) {
		t.Fatalf("submissions=%d result=%+v", submissions, result)
	}
}

func TestCommitStatusSeparatesCallerAndProviderValidationErrors(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	originalTx := common.HexToHash("0x77")
	statusCalls := 0
	wrongDataSet := true
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			return &pdp.AddPiecesResult{TxHash: originalTx, StatusURL: "https://sp.example.com/status/add"}, nil
		},
		getAddedFn: func(_ context.Context, statusURL string) (*pdp.AddPiecesStatus, error) {
			statusCalls++
			if strings.HasSuffix(statusURL, "/not-a-hash") {
				return nil, pdp.ErrInvalidStatusURL
			}
			dataSetID := ref.DataSetID()
			pieceCount := 0
			if wrongDataSet {
				dataSetID = types.NewBigInt(99)
				pieceCount = 1
			}
			return &pdp.AddPiecesStatus{
				TxHash:            originalTx,
				TxStatus:          "confirmed",
				DataSetID:         dataSetID,
				PieceCount:        pieceCount,
				AddMessageOK:      new(true),
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(8)},
			}, nil
		},
	}
	ctx, err := newDataSetContext(testProvider(), client, nil, ref, WithFWSSDataSetReader(defaultTermsReader{ref: ref}))
	if err != nil {
		t.Fatal(err)
	}
	submission, err := ctx.SubmitCommit(context.Background(), CommitRequest{
		Pieces:    []PieceInput{{PieceCID: pieceCID}},
		ExtraData: []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.GetCommitStatus(context.Background(), submission.StatusURL); !errors.Is(err, pdp.ErrInvalidStatus) || errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("provider mismatch error=%v", err)
	}
	wrongDataSet = false
	if _, err := ctx.GetCommitStatus(context.Background(), submission.StatusURL); !errors.Is(err, pdp.ErrInvalidStatus) || errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("missing confirmed pieceCount error=%v", err)
	}
	if _, err := ctx.GetCommitStatus(context.Background(), "https://other.example/status?token=secret"); !errors.Is(err, ErrInvalidArgument) || !errors.Is(err, pdp.ErrStatusURLOrigin) || !errors.Is(err, pdp.ErrInvalidStatusURL) {
		t.Fatalf("caller URL error=%v", err)
	}
	if statusCalls != 2 {
		t.Fatalf("invalid caller URL reached network: statusCalls=%d", statusCalls)
	}
	if _, err := ctx.GetCommitStatus(context.Background(), "https://sp.example.com/status/not-a-hash"); !errors.Is(err, ErrInvalidArgument) || !errors.Is(err, pdp.ErrInvalidStatusURL) || errors.Is(err, pdp.ErrStatusURLOrigin) {
		t.Fatalf("malformed caller URL error=%v", err)
	}
	if statusCalls != 3 {
		t.Fatalf("malformed caller URL statusCalls=%d want 3", statusCalls)
	}
}

func TestCommitStatusDoesNotClassifyProviderRedirectAsInvalidArgument(t *testing.T) {
	targetRequests := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetRequests++
	}))
	t.Cleanup(target.Close)

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path+"?token=secret", http.StatusFound)
	}))
	t.Cleanup(source.Close)
	client, err := pdp.New(source.URL, pdp.WithHTTPClient(source.Client()))
	if err != nil {
		t.Fatal(err)
	}
	provider := testProvider()
	provider.ServiceURL = source.URL
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	ctx, err := NewDataSetContext(provider, client, nil, ref)
	if err != nil {
		t.Fatal(err)
	}
	statusURL := source.URL + "/status/" + common.HexToHash("0x78").Hex()
	status, err := ctx.GetCommitStatus(context.Background(), statusURL)
	if status != nil || !errors.Is(err, pdp.ErrInvalidStatusURL) || !errors.Is(err, pdp.ErrStatusURLOrigin) {
		t.Fatalf("status=%+v error=%v want PDP status URL errors", status, err)
	}
	if errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("provider redirect error matched ErrInvalidArgument: %v", err)
	}
	if targetRequests != 0 {
		t.Fatalf("targetRequests=%d want 0", targetRequests)
	}
}

func TestSubmitCommitDoesNotInvokeCallbackWithoutValidProviderHandle(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	tests := map[string]struct {
		addPieces  func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error)
		wantOrigin bool
	}{
		"network failure": {
			addPieces: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
				return nil, errors.New("network failure")
			},
		},
		"nil result": {
			addPieces: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
				return nil, nil
			},
		},
		"invalid transaction": {
			addPieces: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
				return &pdp.AddPiecesResult{StatusURL: "https://sp.example.com/status"}, nil
			},
		},
		"invalid status URL": {
			addPieces: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
				return &pdp.AddPiecesResult{
					TxHash:    common.HexToHash("0x88"),
					StatusURL: "https://other.example/status?token=secret",
				}, nil
			},
			wantOrigin: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			callbackCalls := 0
			ctx, err := newDataSetContext(testProvider(), &fakePDPProviderClient{addPiecesFn: test.addPieces}, nil, ref, WithFWSSDataSetReader(defaultTermsReader{ref: ref}))
			if err != nil {
				t.Fatal(err)
			}
			_, err = ctx.SubmitCommit(context.Background(), CommitRequest{
				Pieces:      []PieceInput{{PieceCID: pieceCID}},
				ExtraData:   []byte{1},
				OnSubmitted: func(CommitSubmission) { callbackCalls++ },
			})
			if err == nil || test.wantOrigin != errors.Is(err, pdp.ErrStatusURLOrigin) || errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("error=%v wantOrigin=%t", err, test.wantOrigin)
			}
			if callbackCalls != 0 || strings.Contains(err.Error(), "secret") {
				t.Fatalf("callbackCalls=%d error=%v", callbackCalls, err)
			}
		})
	}
}

func TestSubmitCallbacksPropagatePanicValue(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			return &pdp.AddPiecesResult{
				TxHash:    common.HexToHash("0x91"),
				StatusURL: "https://sp.example.com/status/add",
			}, nil
		},
		createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
			return &pdp.CreateDataSetResult{
				TxHash:    common.HexToHash("0x92"),
				StatusURL: "https://sp.example.com/status/create",
			}, nil
		},
	}
	sentinel := &struct{ label string }{label: "callback panic"}
	tests := map[string]func(){
		"provider": func() {
			_, _ = mustWritableProviderContext(t, client).SubmitCreateAndAdd(context.Background(), CreateAndAddRequest{
				Pieces:      []PieceInput{{PieceCID: pieceCID}},
				OnSubmitted: func(CommitSubmission) { panic(sentinel) },
			})
		},
		"data set": func() {
			_, _ = mustWritableDataSetContext(t, client, ref).SubmitCommit(context.Background(), CommitRequest{
				Pieces:      []PieceInput{{PieceCID: pieceCID}},
				ExtraData:   []byte{1},
				OnSubmitted: func(CommitSubmission) { panic(sentinel) },
			})
		},
	}
	for name, call := range tests {
		t.Run(name, func(t *testing.T) {
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				call()
			}()
			if recovered != sentinel {
				t.Fatalf("recovered=%v want original panic value", recovered)
			}
		})
	}
}

func TestCreateAndAddCallbackHandleResumesAfterWaitFailure(t *testing.T) {
	pieceCID := mustPieceInfo(t).CIDv2
	originalTx := common.HexToHash("0x93")
	confirmedTx := common.HexToHash("0x94")
	dataSetID := types.NewBigInt(73)
	statusAvailable := false
	client := &fakePDPProviderClient{
		createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
			return &pdp.CreateDataSetResult{
				TxHash:    originalTx,
				StatusURL: "https://sp.example.com/status/create",
			}, nil
		},
		getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
			if !statusAvailable {
				return nil, errors.New("status unavailable")
			}
			return &pdp.CreateAndAddPiecesStatus{
				Create: &pdp.CreateDataSetStatus{
					CreateMessageHash: originalTx,
					ConfirmedTxHash:   confirmedTx,
					TxStatus:          "confirmed",
					DataSetCreated:    true,
					OK:                new(true),
					DataSetID:         copyBigIntPtr(&dataSetID),
				},
				Add: &pdp.AddPiecesStatus{
					TxHash:            originalTx,
					ConfirmedTxHash:   confirmedTx,
					TxStatus:          "confirmed",
					DataSetID:         dataSetID,
					PieceCount:        1,
					AddMessageOK:      new(true),
					PiecesAdded:       true,
					ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(8)},
				},
			}, nil
		},
	}
	callbackCalls := 0
	var saved CommitSubmission
	_, err := mustWritableProviderContext(t, client).CreateAndAdd(context.Background(), CreateAndAddRequest{
		Pieces: []PieceInput{{PieceCID: pieceCID}},
		OnSubmitted: func(got CommitSubmission) {
			callbackCalls++
			saved = copyCommitSubmission(got)
		},
	})
	if err == nil || callbackCalls != 1 || saved.TransactionID != originalTx.Hex() {
		t.Fatalf("CreateAndAdd error=%v callbackCalls=%d saved=%+v", err, callbackCalls, saved)
	}

	statusAvailable = true
	result, err := mustWritableProviderContext(t, client).WaitForCreateAndAdd(
		context.Background(),
		saved.StatusURL,
		*saved.ClientDataSetID,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsNewDataSet || !result.DataSet.DataSetID().Equal(dataSetID) || result.ConfirmedTransactionID != confirmedTx.Hex() {
		t.Fatalf("resumed result=%+v", result)
	}
}

func TestCommitLifecycleRejectsNilConcreteContexts(t *testing.T) {
	ctx := context.Background()
	var providerContext *ProviderContext
	var dataSetContext *DataSetContext

	tests := []struct {
		name string
		call func() error
	}{
		{
			name: "provider submit",
			call: func() error {
				_, err := providerContext.SubmitCreateAndAdd(ctx, CreateAndAddRequest{})
				return err
			},
		},
		{
			name: "provider get",
			call: func() error {
				_, err := providerContext.GetCreateAndAddStatus(ctx, "", types.BigInt{})
				return err
			},
		},
		{
			name: "provider wait",
			call: func() error {
				_, err := providerContext.WaitForCreateAndAdd(ctx, "", types.BigInt{})
				return err
			},
		},
		{
			name: "data set submit",
			call: func() error {
				_, err := dataSetContext.SubmitCommit(ctx, CommitRequest{})
				return err
			},
		},
		{
			name: "data set get",
			call: func() error {
				_, err := dataSetContext.GetCommitStatus(ctx, "")
				return err
			},
		},
		{
			name: "data set wait",
			call: func() error {
				_, err := dataSetContext.WaitForCommit(ctx, "")
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.call(); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("error=%v want ErrInvalidArgument", err)
			}
		})
	}
}

func TestProviderContextUploadCommitFailureKeepsSubmission(t *testing.T) {
	data := bytes.Repeat([]byte("keep-context-submission"), 128)
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	originalTx := common.HexToHash("0x46")
	var statusAvailable atomic.Bool
	client := &fakePDPProviderClient{
		uploadStreamingFn: func(_ context.Context, r io.Reader, _ pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
			_, _ = io.Copy(io.Discard, r)
			return &pdp.UploadStreamingResult{PieceCID: info.CIDv2, Size: int64(len(data))}, nil
		},
		waitForPieceFn: func(context.Context, cid.Cid, time.Duration) error { return nil },
		createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
			return &pdp.CreateDataSetResult{TxHash: originalTx, StatusURL: "https://sp.example.com/status/create"}, nil
		},
		waitForCreateAndAddFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			if !statusAvailable.Load() {
				return nil, errors.New("status unavailable")
			}
			return &pdp.AddPiecesStatus{
				TxHash:            originalTx,
				DataSetID:         types.NewBigInt(55),
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(77)},
			}, nil
		},
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(defaultTermsReader{}))
		_, err = target.Upload(ctx, bytes.NewReader(data), nil)
	})
	commitErr, ok := errors.AsType[*CommitError](err)
	if !ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Upload error=%v, want CommitError wrapping the confirmation deadline", err)
	}
	if commitErr.PieceCID != info.CIDv2 || commitErr.Size != int64(len(data)) {
		t.Fatalf("CommitError piece=%s size=%d, want %s and %d", commitErr.PieceCID, commitErr.Size, info.CIDv2, len(data))
	}
	if len(commitErr.FailedAttempts) != 1 {
		t.Fatalf("FailedAttempts=%+v, want one", commitErr.FailedAttempts)
	}
	attempt := commitErr.FailedAttempts[0]
	if attempt.Role != CopyRolePrimary || attempt.Stage != CopyStageCommit || !attempt.Explicit || attempt.Err == nil {
		t.Fatalf("FailedAttempt=%+v, want an explicit primary commit failure", attempt)
	}
	if attempt.Submission == nil || attempt.Submission.TransactionID != originalTx.Hex() {
		t.Fatalf("Submission=%+v, want transaction %s", attempt.Submission, originalTx.Hex())
	}

	// A fresh context for the same provider resumes the kept submission.
	statusAvailable.Store(true)
	result, err := mustWritableProviderContext(t, client).WaitForCreateAndAdd(
		context.Background(),
		attempt.Submission.StatusURL,
		*attempt.Submission.ClientDataSetID,
	)
	if err != nil {
		t.Fatalf("WaitForCreateAndAdd: %v", err)
	}
	if !result.DataSet.DataSetID().Equal(types.NewBigInt(55)) || len(result.PieceIDs) != 1 || !result.PieceIDs[0].Equal(types.NewBigInt(77)) {
		t.Fatalf("resumed result=%+v, want data set 55 with piece 77", result)
	}
}

// signedAddPiecesNonce reads the nonce from an add-pieces payload, or from the
// add-pieces half of a create-and-add payload.
func signedAddPiecesNonce(t *testing.T, createAndAdd bool, extraData []byte) *big.Int {
	t.Helper()
	addPayload := extraData
	if createAndAdd {
		outer, err := createAndAddArgs.Unpack(extraData)
		if err != nil {
			t.Fatalf("unpack create-and-add extraData: %v", err)
		}
		addPayload = outer[1].([]byte)
	}
	values, err := addPiecesArgs.Unpack(addPayload)
	if err != nil {
		t.Fatalf("unpack add-pieces extraData: %v", err)
	}
	return values[0].(*big.Int)
}

func TestCommitSubmissionReportsSignedNonce(t *testing.T) {
	pieces := []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}}
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	clientDataSetID := types.NewBigInt(5)
	createPayload, err := encodeCreateDataSetExtraData(testPayer(), clientDataSetID.Big(), nil, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	addPayload, err := encodeAddPiecesExtraData(big.NewInt(1234), [][]ityped.MetadataEntry{{}}, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	suppliedCreateAndAdd, err := encodeCreateAndAddExtraData(createPayload, addPayload)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name         string
		createAndAdd bool
		extraData    []byte
		wantNoNonce  bool
	}{
		{name: "signed add pieces"},
		{name: "signed create and add", createAndAdd: true},
		{name: "caller-supplied create and add", createAndAdd: true, extraData: suppliedCreateAndAdd},
		{name: "caller-supplied add pieces", extraData: addPayload},
		{name: "caller-supplied payload that does not decode", extraData: []byte{0x01, 0x02, 0x03}, wantNoNonce: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var sent []byte
			client := &fakePDPProviderClient{
				addPiecesFn: func(_ context.Context, _ types.BigInt, _ []pdp.AddPieceInput, extraData []byte) (*pdp.AddPiecesResult, error) {
					sent = bytes.Clone(extraData)
					return &pdp.AddPiecesResult{TxHash: common.HexToHash("0x11"), StatusURL: "https://sp.example.com/status/add"}, nil
				},
				createAndAddFn: func(_ context.Context, _ common.Address, _ []pdp.AddPieceInput, extraData []byte) (*pdp.CreateDataSetResult, error) {
					sent = bytes.Clone(extraData)
					return &pdp.CreateDataSetResult{TxHash: common.HexToHash("0x22"), StatusURL: "https://sp.example.com/status/create"}, nil
				},
			}

			var submission *CommitSubmission
			var err error
			if tc.createAndAdd {
				submission, err = mustWritableProviderContext(t, client).SubmitCreateAndAdd(
					context.Background(),
					CreateAndAddRequest{Pieces: pieces, ExtraData: tc.extraData},
				)
			} else {
				submission, err = mustWritableDataSetContext(t, client, ref).SubmitCommit(
					context.Background(),
					CommitRequest{Pieces: pieces, ExtraData: tc.extraData},
				)
			}
			if err != nil {
				t.Fatalf("submit: %v", err)
			}
			if tc.wantNoNonce {
				if submission.Nonce != nil {
					t.Fatalf("Nonce=%s, want nil", submission.Nonce)
				}
				return
			}
			want := signedAddPiecesNonce(t, tc.createAndAdd, sent)
			if submission.Nonce == nil || submission.Nonce.Big().Cmp(want) != 0 {
				t.Fatalf("Nonce=%v, want %s from the submitted extraData", submission.Nonce, want)
			}
		})
	}
}

func TestCommitSubmissionJSONKeepsNonce(t *testing.T) {
	nonce := types.NewBigInt(1234)
	submission := CommitSubmission{
		Kind:          CommitKindAddPieces,
		TransactionID: common.HexToHash("0x11").Hex(),
		StatusURL:     "https://sp.example.com/status/add",
		PieceCIDs:     []cid.Cid{mustPieceInfo(t).CIDv2},
		Nonce:         &nonce,
	}
	encoded, err := json.Marshal(submission)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded CommitSubmission
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.Nonce == nil || !decoded.Nonce.Equal(nonce) {
		t.Fatalf("Nonce=%v, want %s", decoded.Nonce, nonce)
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatalf("Unmarshal fields: %v", err)
	}
	delete(fields, "nonce")
	withoutNonce, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("Marshal without nonce: %v", err)
	}
	var legacy CommitSubmission
	if err := json.Unmarshal(withoutNonce, &legacy); err != nil {
		t.Fatalf("Unmarshal without nonce: %v", err)
	}
	if legacy.Nonce != nil || legacy.TransactionID != submission.TransactionID {
		t.Fatalf("decoded=%+v, want nil Nonce and transaction %s", legacy, submission.TransactionID)
	}
}

const chainCheckTx = "0x00000000000000000000000000000000000000000000000000000000000000aa"

func chainCheckStatusURL() string {
	return "https://sp.example.com/pdp/data-sets/42/pieces/added/" + chainCheckTx
}

// chainCheckDataSetContext returns a context for data set 42 whose commit
// waits can confirm from the reader, with a short status round.
func chainCheckDataSetContext(t *testing.T, client *fakePDPProviderClient, reader *fakeFWSSDataSetReader) *DataSetContext {
	t.Helper()
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	if reader.info == nil {
		reader.info = &warmstorage.DataSetInfo{
			DataSetID: ref.DataSetID(), ProviderID: ref.ProviderID(), ClientDataSetID: ref.ClientDataSetID(),
			Payer: testPayer(), StorageTermsID: new(common.Hash),
		}
	}
	target := mustWritableDataSetContext(t, client, ref, WithFWSSDataSetReader(reader))
	target.core.commitStatusRound = 50 * time.Millisecond
	return target
}

func recordedPieces(dataSetID uint64, pieceIDs ...uint64) func(context.Context, common.Address, types.BigInt, int) (*warmstorage.AddedPieces, error) {
	return func(_ context.Context, payer common.Address, _ types.BigInt, pieceCount int) (*warmstorage.AddedPieces, error) {
		if payer != testPayer() || pieceCount != len(pieceIDs) {
			return nil, errors.New("unexpected record lookup")
		}
		ids := make([]types.BigInt, len(pieceIDs))
		for i, id := range pieceIDs {
			ids[i] = types.NewBigInt(id)
		}
		return &warmstorage.AddedPieces{DataSetID: types.NewBigInt(dataSetID), PieceIDs: ids}, nil
	}
}

func pendingAddStatus() *pdp.AddPiecesStatus {
	return &pdp.AddPiecesStatus{TxHash: common.HexToHash(chainCheckTx), TxStatus: "pending", DataSetID: types.NewBigInt(42)}
}

func confirmedAddStatus(confirmedTx common.Hash, pieceIDs ...uint64) *pdp.AddPiecesStatus {
	ids := make([]types.BigInt, len(pieceIDs))
	for i, id := range pieceIDs {
		ids[i] = types.NewBigInt(id)
	}
	return &pdp.AddPiecesStatus{
		TxHash:            common.HexToHash(chainCheckTx),
		ConfirmedTxHash:   confirmedTx,
		TxStatus:          "confirmed",
		DataSetID:         types.NewBigInt(42),
		PieceCount:        len(ids),
		AddMessageOK:      new(true),
		PiecesAdded:       true,
		ConfirmedPieceIDs: ids,
	}
}

func assertPieceIDs(t *testing.T, got []types.BigInt, want ...uint64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("piece IDs=%v, want %v", got, want)
	}
	for i := range want {
		if !got[i].Equal(types.NewBigInt(want[i])) {
			t.Fatalf("piece IDs=%v, want %v", got, want)
		}
	}
}

func TestDecideCommitRound(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		sp    commitRoundSP
		chain commitRoundChain
		want  commitRoundAction
	}{
		{"provider success needs no record", commitSPConfirmed, commitChainNotRead, commitActionReturnSP},
		{"pending waits on a match", commitSPPending, commitChainMatch, commitActionWait},
		{"pending waits without a record", commitSPPending, commitChainNone, commitActionWait},
		{"pending waits when the record is unreadable", commitSPPending, commitChainUnreadable, commitActionWait},
		{"rejection yields to a match", commitSPRejected, commitChainMatch, commitActionReturnChain},
		{"rejection stands without a record", commitSPRejected, commitChainNone, commitActionReject},
		{"rejection stands when the record is unreadable", commitSPRejected, commitChainUnreadable, commitActionReject},
		{"query error yields to a match", commitSPQueryError, commitChainMatch, commitActionReturnChain},
		{"query error waits without a record", commitSPQueryError, commitChainNone, commitActionWait},
		{"query error waits when the record is unreadable", commitSPQueryError, commitChainUnreadable, commitActionWait},
		{"pending waits without a usable reader", commitSPPending, commitChainNoReader, commitActionWait},
		{"rejection stands without a usable reader", commitSPRejected, commitChainNoReader, commitActionReject},
		{"query error ends the wait without a usable reader", commitSPQueryError, commitChainNoReader, commitActionStatusError},
		{"conflict while pending", commitSPPending, commitChainConflict, commitActionConflict},
		{"conflict after rejection", commitSPRejected, commitChainConflict, commitActionConflict},
		{"conflict after a query error", commitSPQueryError, commitChainConflict, commitActionConflict},
	}
	for _, tc := range tests {
		if got := decideCommitRound(tc.sp, tc.chain); got != tc.want {
			t.Errorf("%s: decideCommitRound=%d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestCommitProviderSuccessSkipsChainRecord(t *testing.T) {
	t.Parallel()
	confirmedTx := common.HexToHash("0xbb")
	reader := &fakeFWSSDataSetReader{}
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			return &pdp.AddPiecesResult{TxHash: common.HexToHash(chainCheckTx), StatusURL: chainCheckStatusURL()}, nil
		},
		getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return confirmedAddStatus(confirmedTx, 8), nil
		},
	}
	target := chainCheckDataSetContext(t, client, reader)

	result, err := target.Commit(context.Background(), CommitRequest{Pieces: []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}}})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	assertPieceIDs(t, result.PieceIDs, 8)
	if result.ConfirmedTransactionID != confirmedTx.Hex() || reader.addedCalls != 0 {
		t.Fatalf("result=%+v record reads=%d, want the provider result without a chain read", result, reader.addedCalls)
	}
}

func TestWaitForCommitConfirmsFromChainRecord(t *testing.T) {
	t.Parallel()
	nonce := types.NewBigInt(99)
	providerDown := errors.New("provider status unavailable")
	httpTimeout := &url.Error{Op: "Get", URL: chainCheckStatusURL(), Err: context.DeadlineExceeded}

	t.Run("status timeouts keep the wait going until the record appears", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{}
		reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
			if reader.addedCalls == 1 {
				return nil, warmstorage.ErrNotFound
			}
			return recordedPieces(42, 8, 9)(ctx, payer, nonce, count)
		}
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return nil, httpTimeout
		}}
		target := chainCheckDataSetContext(t, client, reader)

		result, err := target.WaitForCommit(context.Background(), chainCheckStatusURL(), WithCommitNonce(nonce, 2))
		if err != nil {
			t.Fatalf("WaitForCommit: %v", err)
		}
		assertPieceIDs(t, result.PieceIDs, 8, 9)
		if result.TransactionID != chainCheckTx || result.ConfirmedTransactionID != "" || reader.addedCalls != 2 {
			t.Fatalf("result=%+v record reads=%d, want the chain result after a second read", result, reader.addedCalls)
		}
	})

	t.Run("the chain record still confirms while the provider stalls", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8)}
		client := &fakePDPProviderClient{getAddedFn: func(ctx context.Context, _ string) (*pdp.AddPiecesStatus, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		result, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if err != nil || ctx.Err() != nil {
			t.Fatalf("WaitForCommit error=%v ctx=%v, want the chain result within one status round", err, ctx.Err())
		}
		assertPieceIDs(t, result.PieceIDs, 8)
	})

	t.Run("a pending provider is awaited even when the record matches", func(t *testing.T) {
		t.Parallel()
		confirmedTx := common.HexToHash("0xcc")
		reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8)}
		var statusCalls atomic.Int32
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			if statusCalls.Add(1) == 1 {
				return pendingAddStatus(), nil
			}
			return confirmedAddStatus(confirmedTx, 8), nil
		}}
		target := chainCheckDataSetContext(t, client, reader)

		result, err := target.WaitForCommit(context.Background(), chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if err != nil {
			t.Fatalf("WaitForCommit: %v", err)
		}
		if result.ConfirmedTransactionID != confirmedTx.Hex() || statusCalls.Load() != 2 || reader.addedCalls != 1 {
			t.Fatalf("result=%+v status calls=%d record reads=%d, want the provider result", result, statusCalls.Load(), reader.addedCalls)
		}
	})

	t.Run("a deadline returns a matching record seen earlier", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8)}
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return pendingAddStatus(), nil
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()

		result, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if err != nil {
			t.Fatalf("WaitForCommit: %v", err)
		}
		assertPieceIDs(t, result.PieceIDs, 8)
	})

	t.Run("a deadline without a record keeps the last status error", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{}
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return nil, providerDown
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()

		_, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, providerDown) {
			t.Fatalf("error=%v, want context.DeadlineExceeded with the last status error", err)
		}
	})

	t.Run("a status query cut short keeps the provider's earlier error", func(t *testing.T) {
		t.Parallel()
		unavailable := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("down")),
				Request:    req,
			}, nil
		})
		provider, err := pdp.New("https://sp.example.com", pdp.WithHTTPClient(&http.Client{Transport: unavailable}), pdp.WithMaxRetries(1))
		if err != nil {
			t.Fatal(err)
		}
		client := &fakePDPProviderClient{getAddedFn: provider.GetAddPiecesStatus}
		target := chainCheckDataSetContext(t, client, &fakeFWSSDataSetReader{})
		target.core.commitStatusRound = 3 * time.Second
		// The first round completes its retries; the round after the poll
		// interval has less time than the retry delay.
		ctx, cancel := context.WithTimeout(context.Background(), commitPollInterval+2*time.Second)
		defer cancel()

		_, err = target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		httpErr, ok := errors.AsType[*pdp.HTTPError](err)
		if !errors.Is(err, context.DeadlineExceeded) || !ok || httpErr.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("error=%v, want context.DeadlineExceeded with the provider's 503", err)
		}
	})

	t.Run("a record for another data set is a conflict", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(43, 8)}
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return nil, providerDown
		}}
		target := chainCheckDataSetContext(t, client, reader)

		_, err := target.WaitForCommit(context.Background(), chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if !errors.Is(err, ErrDataSetCorrelationConflict) {
			t.Fatalf("error=%v, want ErrDataSetCorrelationConflict", err)
		}
	})

	t.Run("an invalid status URL error returns at once", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8)}
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return nil, pdp.ErrInvalidStatusURL
		}}
		target := chainCheckDataSetContext(t, client, reader)

		_, err := target.WaitForCommit(context.Background(), chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if !errors.Is(err, ErrInvalidArgument) || reader.addedCalls != 0 {
			t.Fatalf("error=%v record reads=%d, want ErrInvalidArgument without a chain read", err, reader.addedCalls)
		}
	})
}

func TestWaitForCommitTrustsOnlyCurrentChainState(t *testing.T) {
	t.Parallel()
	nonce := types.NewBigInt(99)
	providerDown := errors.New("provider status unavailable")

	t.Run("a record removed by a reorg is not returned", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{}
		reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
			if reader.addedCalls == 1 {
				return recordedPieces(42, 8)(ctx, payer, nonce, count)
			}
			return nil, warmstorage.ErrNotFound
		}
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return pendingAddStatus(), nil
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), commitPollInterval+time.Second)
		defer cancel()

		result, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if result != nil || !errors.Is(err, context.DeadlineExceeded) || reader.addedCalls != 2 {
			t.Fatalf("result=%+v error=%v record reads=%d, want the deadline error after the record disappeared", result, err, reader.addedCalls)
		}
	})

	t.Run("a rejection after the record disappears ends the wait", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{}
		reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
			if reader.addedCalls == 1 {
				return recordedPieces(42, 8)(ctx, payer, nonce, count)
			}
			return nil, warmstorage.ErrNotFound
		}
		var statusCalls atomic.Int32
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			if statusCalls.Add(1) == 1 {
				return pendingAddStatus(), nil
			}
			return &pdp.AddPiecesStatus{TxHash: common.HexToHash(chainCheckTx), TxStatus: "reorged", DataSetID: types.NewBigInt(42)}, pdp.ErrTxRejected
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		result, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if _, ok := errors.AsType[*CommitRejectedError](err); !ok || result != nil || reader.addedCalls != 2 {
			t.Fatalf("result=%+v error=%v record reads=%d, want the provider's rejection after the record disappeared", result, err, reader.addedCalls)
		}
	})

	t.Run("the provider still confirms while chain reads stall", func(t *testing.T) {
		t.Parallel()
		confirmedTx := common.HexToHash("0xdd")
		reader := &fakeFWSSDataSetReader{addedFn: func(ctx context.Context, _ common.Address, _ types.BigInt, _ int) (*warmstorage.AddedPieces, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		var statusCalls atomic.Int32
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			if statusCalls.Add(1) == 1 {
				return pendingAddStatus(), nil
			}
			return confirmedAddStatus(confirmedTx, 8), nil
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		result, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if err != nil || result.ConfirmedTransactionID != confirmedTx.Hex() {
			t.Fatalf("result=%+v error=%v, want the provider's confirmation", result, err)
		}
	})

	t.Run("a recovered provider clears the earlier status error", func(t *testing.T) {
		t.Parallel()
		var statusCalls atomic.Int32
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			if statusCalls.Add(1) == 1 {
				return nil, providerDown
			}
			return pendingAddStatus(), nil
		}}
		target := chainCheckDataSetContext(t, client, &fakeFWSSDataSetReader{})
		ctx, cancel := context.WithTimeout(context.Background(), commitPollInterval+time.Second)
		defer cancel()

		_, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, providerDown) || statusCalls.Load() != 2 {
			t.Fatalf("error=%v status calls=%d, want a deadline without the earlier status error", err, statusCalls.Load())
		}
	})

	t.Run("a short deadline still leaves time for the chain read", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8)}
		client := &fakePDPProviderClient{getAddedFn: func(ctx context.Context, _ string) (*pdp.AddPiecesStatus, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		target := chainCheckDataSetContext(t, client, reader)
		target.core.commitStatusRound = 0
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		result, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if err != nil {
			t.Fatalf("WaitForCommit: %v", err)
		}
		assertPieceIDs(t, result.PieceIDs, 8)
	})

	t.Run("a context without a payer keeps provider-only waiting", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8)}
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return nil, providerDown
		}}
		ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
		target := mustDataSetContext(t, client, ref, WithFWSSDataSetReader(reader))
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if !errors.Is(err, providerDown) || errors.Is(err, context.DeadlineExceeded) || reader.addedCalls != 0 {
			t.Fatalf("error=%v record reads=%d, want the provider error without a chain read", err, reader.addedCalls)
		}
	})
}

func TestSharedCreateTracksNonceVerification(t *testing.T) {
	pieces := []cid.Cid{batchTestPiece(t, "first").PieceCID, batchTestPiece(t, "second").PieceCID}
	for _, tc := range []struct {
		name         string
		pieceIDs     []uint64
		providerErr  error
		wantVerified bool
	}{
		{"provider only", []uint64{8}, nil, false},
		{"single piece recovered from chain", []uint64{8}, errors.New("status unavailable"), true},
		{"batch confirmed by both", []uint64{8, 9}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientID := types.NewBigInt(7)
			reader := &fakeFWSSDataSetReader{
				info:    matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), clientID),
				addedFn: recordedPieces(42, tc.pieceIDs...),
			}
			client := &fakePDPProviderClient{
				waitForCreateAndAddFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
					if tc.providerErr != nil {
						return nil, tc.providerErr
					}
					return confirmedAddStatus(common.HexToHash("0xbb"), tc.pieceIDs...), nil
				},
			}
			target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			result, err := target.waitForCommit(ctx, CommitSubmission{
				Kind: CommitKindCreateAndAdd, TransactionID: chainCheckTx,
				StatusURL:  "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx,
				ProviderID: target.ProviderID(), Identity: target.ContextIdentity(),
				ClientDataSetID: &clientID, Nonce: new(types.NewBigInt(99)), PieceCIDs: pieces[:len(tc.pieceIDs)],
			})
			if err != nil {
				t.Fatal(err)
			}
			if !result.DataSet.Equal(testDataSetRef(types.NewBigInt(42), clientID)) || result.DataSet.verifiedByNonce != tc.wantVerified {
				t.Fatalf("data set=%+v, want 42 with nonce verification=%t", result.DataSet, tc.wantVerified)
			}
		})
	}
}

func TestWaitForCreateAndAddConfirmsFromVerifiedRecord(t *testing.T) {
	t.Parallel()
	statusURL := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
	tests := []struct {
		name                  string
		recordClientID        uint64
		recordServiceProvider common.Address
		wantConflict          bool
		wantDataSetID         uint64
		wantNewDataSet        bool
		wantClientDataSetID   uint64
	}{
		{name: "matching data set", recordClientID: 7, wantDataSetID: 55, wantNewDataSet: true, wantClientDataSetID: 7},
		{
			name:                  "data set created by a former worker",
			recordClientID:        7,
			recordServiceProvider: common.HexToAddress("0x8888"),
			wantDataSetID:         55,
			wantNewDataSet:        true,
			wantClientDataSetID:   7,
		},
		{name: "data set with another client data-set ID", recordClientID: 8, wantConflict: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := testProvider()
			reader := &fakeFWSSDataSetReader{
				addedFn: recordedPieces(55, 0),
				info: &warmstorage.DataSetInfo{
					DataSetID:       types.NewBigInt(55),
					Payer:           testPayer(),
					ClientDataSetID: types.NewBigInt(tc.recordClientID),
					ProviderID:      provider.ID,
					ServiceProvider: cmp.Or(tc.recordServiceProvider, provider.ServiceProvider),
				},
			}
			client := &fakePDPProviderClient{getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
				return nil, errors.New("provider status unavailable")
			}}
			target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
			target.core.commitStatusRound = 50 * time.Millisecond

			result, err := target.WaitForCreateAndAdd(
				context.Background(),
				statusURL,
				types.NewBigInt(7),
				WithCommitNonce(types.NewBigInt(99), 1),
			)
			if tc.wantConflict {
				if !errors.Is(err, ErrDataSetCorrelationConflict) || reader.addedCalls != 2 || reader.calls != 2 {
					t.Fatalf("error=%v record reads=%d data-set reads=%d, want ErrDataSetCorrelationConflict after a second reading",
						err, reader.addedCalls, reader.calls)
				}
				return
			}
			if err != nil {
				t.Fatalf("WaitForCreateAndAdd: %v", err)
			}
			if !result.DataSet.DataSetID().Equal(types.NewBigInt(tc.wantDataSetID)) ||
				!result.DataSet.ClientDataSetID().Equal(types.NewBigInt(tc.wantClientDataSetID)) ||
				!result.DataSet.ProviderID().Equal(provider.ID) ||
				result.IsNewDataSet != tc.wantNewDataSet ||
				!reader.gotID.Equal(types.NewBigInt(55)) {
				t.Fatalf("result=%+v, want data set 55 built from the record", result)
			}
			assertPieceIDs(t, result.PieceIDs, 0)

			status, err := target.GetCreateAndAddStatus(context.Background(), statusURL, types.NewBigInt(7), WithCommitNonce(types.NewBigInt(99), 1))
			if err != nil || status.Kind != CommitKindCreateAndAdd || status.State != CommitStateConfirmed {
				t.Fatalf("status=%+v error=%v, want a confirmed create-and-add status from the record", status, err)
			}
		})
	}
}

func TestCommitNonceOptionRejectsInvalidInputBeforeRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		statusURL  string
		pieceCount int
	}{
		{name: "non-positive piece count", statusURL: chainCheckStatusURL(), pieceCount: 0},
		{name: "status URL without a transaction hash", statusURL: "https://sp.example.com/status/add", pieceCount: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var statusCalls atomic.Int32
			client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
				statusCalls.Add(1)
				return pendingAddStatus(), nil
			}}
			target := chainCheckDataSetContext(t, client, &fakeFWSSDataSetReader{})

			_, err := target.WaitForCommit(context.Background(), tc.statusURL, WithCommitNonce(types.NewBigInt(99), tc.pieceCount))
			if !errors.Is(err, ErrInvalidArgument) || statusCalls.Load() != 0 {
				t.Fatalf("error=%v status calls=%d, want ErrInvalidArgument before any request", err, statusCalls.Load())
			}
		})
	}
}

func TestGetCommitStatusReturnsPendingWithoutChainRead(t *testing.T) {
	t.Parallel()
	client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
		return pendingAddStatus(), nil
	}}
	for _, ids := range [][]uint64{{8}, {8, 9}} {
		reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, ids...)}
		target := chainCheckDataSetContext(t, client, reader)
		status, err := target.GetCommitStatus(t.Context(), chainCheckStatusURL(), WithCommitNonce(types.NewBigInt(99), len(ids)))
		if err != nil || status == nil || status.State != CommitStatePending || len(status.PieceIDs) != 0 || reader.addedCalls != 0 {
			t.Fatalf("count=%d status=%+v error=%v record reads=%d, want pending without a chain read", len(ids), status, err, reader.addedCalls)
		}
	}
}

func TestGetCommitStatusConfirmsRejectedCommitFromChainRecord(t *testing.T) {
	t.Parallel()
	reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8, 9)}
	client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
		return &pdp.AddPiecesStatus{
			TxHash:       common.HexToHash(chainCheckTx),
			TxStatus:     "failed",
			DataSetID:    types.NewBigInt(42),
			AddMessageOK: new(false),
		}, pdp.ErrTxRejected
	}}
	target := chainCheckDataSetContext(t, client, reader)

	status, err := target.GetCommitStatus(context.Background(), chainCheckStatusURL(), WithCommitNonce(types.NewBigInt(99), 2))
	if err != nil {
		t.Fatalf("GetCommitStatus: %v", err)
	}
	if status.Kind != CommitKindAddPieces || status.State != CommitStateConfirmed ||
		status.DataSet == nil || !status.DataSet.DataSetID().Equal(types.NewBigInt(42)) {
		t.Fatalf("status=%+v, want a confirmed status from the chain record", status)
	}
	assertPieceIDs(t, status.PieceIDs, 8, 9)
}

func TestCommitChecksChainRecordOnlyForSDKSignedRequests(t *testing.T) {
	t.Parallel()
	providerDown := errors.New("provider status unavailable")
	addPayload, err := encodeAddPiecesExtraData(big.NewInt(1234), [][]ityped.MetadataEntry{{}}, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	createPayload, err := encodeCreateDataSetExtraData(testPayer(), big.NewInt(7), nil, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	createAndAddPayload, err := encodeCreateAndAddExtraData(createPayload, addPayload)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name         string
		createAndAdd bool
		extraData    []byte
		wantRecord   bool
	}{
		{name: "SDK-signed commit confirms from the record", wantRecord: true},
		{name: "SDK-signed create-and-add confirms from the record", createAndAdd: true, wantRecord: true},
		{name: "caller-signed commit waits on the provider alone", extraData: addPayload},
		{name: "caller-signed create-and-add waits on the provider alone", createAndAdd: true, extraData: createAndAddPayload},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pieces := []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}}
			reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8)}
			client := &fakePDPProviderClient{
				addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
					return &pdp.AddPiecesResult{TxHash: common.HexToHash(chainCheckTx), StatusURL: chainCheckStatusURL()}, nil
				},
				getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
					return nil, providerDown
				},
				createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
					return &pdp.CreateDataSetResult{
						TxHash:    common.HexToHash(chainCheckTx),
						StatusURL: "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx,
					}, nil
				},
				getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
					return nil, providerDown
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			var (
				result *CommitResult
				err    error
			)
			if tc.createAndAdd {
				provider := testProvider()
				reader.info = &warmstorage.DataSetInfo{
					DataSetID:       types.NewBigInt(42),
					Payer:           testPayer(),
					ClientDataSetID: types.NewBigInt(7),
					ProviderID:      provider.ID,
					ServiceProvider: provider.ServiceProvider,
				}
				clientDataSetID := types.NewBigInt(7)
				target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
				target.core.commitStatusRound = 50 * time.Millisecond
				result, err = target.CreateAndAdd(ctx, CreateAndAddRequest{Pieces: pieces, ExtraData: tc.extraData, ClientDataSetID: &clientDataSetID})
			} else {
				target := chainCheckDataSetContext(t, client, reader)
				result, err = target.Commit(ctx, CommitRequest{Pieces: pieces, ExtraData: tc.extraData})
			}
			if tc.wantRecord {
				if err != nil {
					t.Fatalf("commit: %v", err)
				}
				assertPieceIDs(t, result.PieceIDs, 8)
				return
			}
			if !errors.Is(err, providerDown) || reader.addedCalls != 0 {
				t.Fatalf("error=%v record reads=%d, want the provider error without a chain read", err, reader.addedCalls)
			}
		})
	}
}

func TestWaitForCommitEndsOnStatusErrorOnceReaderCloses(t *testing.T) {
	t.Parallel()
	nonce := types.NewBigInt(99)
	providerDown := errors.New("provider status unavailable")

	t.Run("a closed reader leaves the provider error to end the wait", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{addedFn: func(context.Context, common.Address, types.BigInt, int) (*warmstorage.AddedPieces, error) {
			return nil, warmstorage.ErrClosed
		}}
		var statusCalls atomic.Int32
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			statusCalls.Add(1)
			return nil, providerDown
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if !errors.Is(err, providerDown) || ctx.Err() != nil || statusCalls.Load() != 1 {
			t.Fatalf("error=%v ctx=%v status calls=%d, want the first provider error", err, ctx.Err(), statusCalls.Load())
		}
	})

	t.Run("a closed reader keeps the provider error over a query cut short", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{}
		reader.addedFn = func(context.Context, common.Address, types.BigInt, int) (*warmstorage.AddedPieces, error) {
			if reader.addedCalls == 1 {
				return nil, warmstorage.ErrNotFound
			}
			return nil, warmstorage.ErrClosed
		}
		var statusCalls atomic.Int32
		client := &fakePDPProviderClient{getAddedFn: func(ctx context.Context, _ string) (*pdp.AddPiecesStatus, error) {
			if statusCalls.Add(1) == 1 {
				return nil, providerDown
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if !errors.Is(err, providerDown) || errors.Is(err, context.DeadlineExceeded) || statusCalls.Load() != 2 {
			t.Fatalf("error=%v status calls=%d, want the provider error from before the round timeout", err, statusCalls.Load())
		}
	})

	t.Run("a record read before the reader closed is still returned", func(t *testing.T) {
		t.Parallel()
		reader := &fakeFWSSDataSetReader{}
		reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
			if reader.addedCalls == 1 {
				return recordedPieces(42, 8)(ctx, payer, nonce, count)
			}
			return nil, warmstorage.ErrClosed
		}
		var statusCalls atomic.Int32
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			if statusCalls.Add(1) == 1 {
				return pendingAddStatus(), nil
			}
			return nil, providerDown
		}}
		target := chainCheckDataSetContext(t, client, reader)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		result, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(nonce, 1))
		if err != nil || statusCalls.Load() != 2 {
			t.Fatalf("error=%v status calls=%d, want the earlier record once the provider fails", err, statusCalls.Load())
		}
		assertPieceIDs(t, result.PieceIDs, 8)
	})
}

func TestCreateAndAddRecordMismatchMustRepeat(t *testing.T) {
	t.Parallel()
	statusURL := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
	providerDown := errors.New("provider status unavailable")
	provider := testProvider()
	record := func(clientDataSetID uint64) *warmstorage.DataSetInfo {
		return &warmstorage.DataSetInfo{
			DataSetID:       types.NewBigInt(55),
			Payer:           testPayer(),
			ClientDataSetID: types.NewBigInt(clientDataSetID),
			ProviderID:      provider.ID,
			ServiceProvider: provider.ServiceProvider,
		}
	}
	reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(55, 0)}
	reader.infoFn = func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, error) {
		if reader.calls == 1 {
			return record(8), nil
		}
		return record(7), nil
	}
	client := &fakePDPProviderClient{getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
		return nil, providerDown
	}}
	target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
	target.core.commitStatusRound = 50 * time.Millisecond

	_, err := target.GetCreateAndAddStatus(context.Background(), statusURL, types.NewBigInt(7), WithCommitNonce(types.NewBigInt(99), 1))
	if !errors.Is(err, providerDown) || errors.Is(err, ErrDataSetCorrelationConflict) || reader.calls != 2 {
		t.Fatalf("error=%v data-set reads=%d, want the provider error once a second reading disagrees", err, reader.calls)
	}
}

func TestCommitNonceChecksProviderPieceCount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		withReader bool
		status     bool
	}{
		{name: "wait with a reader", withReader: true},
		{name: "status check with a reader", withReader: true, status: true},
		{name: "wait without a reader"},
		{name: "status check without a reader", status: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8, 9)}
			client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
				return confirmedAddStatus(common.HexToHash("0xbb"), 8), nil
			}}
			var target *DataSetContext
			if tc.withReader {
				target = chainCheckDataSetContext(t, client, reader)
			} else {
				target = mustWritableDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)))
			}
			opt := WithCommitNonce(types.NewBigInt(99), 2)

			var err error
			if tc.status {
				_, err = target.GetCommitStatus(context.Background(), chainCheckStatusURL(), opt)
			} else {
				_, err = target.WaitForCommit(context.Background(), chainCheckStatusURL(), opt)
			}
			if !errors.Is(err, pdp.ErrInvalidStatus) || reader.addedCalls != 0 {
				t.Fatalf("error=%v record reads=%d, want pdp.ErrInvalidStatus without a chain read", err, reader.addedCalls)
			}
		})
	}
}

func TestSharedCreateRejectsChangedProviderConfirmation(t *testing.T) {
	pieces := []cid.Cid{batchTestPiece(t, "one").PieceCID, batchTestPiece(t, "two").PieceCID}
	ids := []uint64{8, 9}
	for _, tc := range []struct {
		name             string
		count, confirmed int
		pendingFirst     bool
		wantErr          error
	}{
		{"single piece", 1, 1, true, ErrDataSetCorrelationConflict},
		{"wrong piece count", 1, 2, true, pdp.ErrInvalidStatus},
		{"batch", 2, 2, false, ErrDataSetCorrelationConflict},
		{"batch after pending add", 2, 2, true, ErrDataSetCorrelationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := types.NewBigInt(7)
				reader := &fakeFWSSDataSetReader{
					info:    matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(55), id),
					addedFn: recordedPieces(55, ids[:tc.count]...),
				}
				client := &fakePDPProviderClient{waitForCreateAndAddFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
					if tc.pendingFirst && reader.addedCalls == 0 {
						status := pendingAddStatus()
						status.DataSetID = types.NewBigInt(55)
						return status, nil
					}
					status := confirmedAddStatus(common.HexToHash("0xbb"), ids[:tc.confirmed]...)
					status.DataSetID = types.NewBigInt(56)
					return status, nil
				}}
				target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
				ctx, cancel := context.WithTimeout(t.Context(), 2*commitPollInterval)
				defer cancel()
				result, err := target.waitForCommit(ctx, CommitSubmission{
					Kind: CommitKindCreateAndAdd, TransactionID: chainCheckTx, StatusURL: "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx,
					ProviderID: target.ProviderID(), Identity: target.ContextIdentity(), ClientDataSetID: &id, Nonce: new(types.NewBigInt(99)),
					PieceCIDs: pieces[:tc.count],
				})
				state := &sharedUploadTarget{clientDataSetID: id, changed: make(chan struct{})}
				targets := newUploadTargets(context.Background(), time.Second, time.Minute)
				err = targets.finishSharedCreate(state, id, target.ProviderID(), result, err)
				recovery, ok := errors.AsType[*CommitRecoveryError](err)
				if result != nil || !errors.Is(err, tc.wantErr) || !ok || recovery.Submission() == nil || len(recovery.PieceCIDs()) != tc.count {
					t.Fatalf("result=%+v error=%v, want a recoverable %v", result, err, tc.wantErr)
				}
				if reader.addedCalls != 1 || !state.refVisible || state.ref == nil || !state.ref.Equal(testDataSetRef(types.NewBigInt(55), id)) {
					t.Fatalf("state=%+v reads=%d, want verified data set 55", state, reader.addedCalls)
				}
				reader.findInfo = matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(56), id)
				var snapshot uploadTargetSnapshot
				snapshot.captureLocked(state)
				if ref, err := snapshot.resolve(ctx, target); ref != nil || !errors.Is(err, ErrDataSetCorrelationConflict) {
					t.Fatalf("recovered data set=%+v error=%v, want a conflict", ref, err)
				}
			})
		})
	}
}

func TestSharedCreateDiscardsInvalidatedRecord(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr error
		reorg   bool
		wantErr error
	}{
		{"nonce disappeared", warmstorage.ErrNotFound, false, context.DeadlineExceeded},
		{"nonce conflicted", ErrDataSetCorrelationConflict, false, ErrDataSetCorrelationConflict},
		{"not found with conflict", errors.Join(warmstorage.ErrNotFound, ErrDataSetCorrelationConflict), false, ErrDataSetCorrelationConflict},
		{"reorg with no reader", warmstorage.ErrClosed, true, pdp.ErrTxRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := types.NewBigInt(7)
				reader := &fakeFWSSDataSetReader{info: matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), id)}
				reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
					if reader.addedCalls == 1 {
						return recordedPieces(42, 8)(ctx, payer, nonce, count)
					}
					return nil, tc.readErr
				}
				client := &fakePDPProviderClient{waitForCreateAndAddFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
					status := pendingAddStatus()
					if tc.reorg && reader.addedCalls > 0 {
						status.TxStatus = "reorged"
						return status, pdp.ErrTxRejected
					}
					return status, nil
				}}
				target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
				ctx, cancel := context.WithTimeout(t.Context(), commitPollInterval+time.Second)
				defer cancel()
				url := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
				result, err := target.WaitForCreateAndAdd(ctx, url, id, WithCommitNonce(types.NewBigInt(99), 1))
				if _, verified := errors.AsType[*verifiedCreateError](err); verified || result != nil || !errors.Is(err, tc.wantErr) || reader.addedCalls != 2 {
					t.Fatalf("result=%+v error=%v verified=%t, want %v without a reference", result, err, verified, tc.wantErr)
				}
			})
		})
	}
}

func TestDirectUploadRetainsVerifiedIDOnMixedNonceReadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sp := newDirectUploadSP(t, 58)
		sp.reader.info.DataSetID = testID(42)
		sp.client.waitForCreateAndAddFn = func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			if sp.reader.addedCalls < 2 {
				return pendingAddStatus(), nil
			}
			status := confirmedAddStatus(common.HexToHash("0xbb"), 8)
			status.DataSetID = testID(43)
			return status, nil
		}
		sp.reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, n int) (*warmstorage.AddedPieces, error) {
			if sp.reader.addedCalls == 1 {
				return recordedPieces(42, 8)(ctx, payer, nonce, n)
			}
			return nil, errors.Join(warmstorage.ErrNotFound, io.ErrUnexpectedEOF)
		}
		svc := mustNewService(t, Options{})
		ctx, cancel := context.WithTimeout(t.Context(), 2*commitPollInterval+time.Second)
		defer cancel()
		out := <-startDirectUpload(ctx, svc, 'a', sp.target)
		if !errors.Is(out.err, ErrDataSetCorrelationConflict) || out.result != nil || sp.reader.addedCalls != 2 {
			t.Fatalf("result=%+v, err=%v, reads=%d, expected conflict with verified 42", out.result, out.err, sp.reader.addedCalls)
		}
	})
}
