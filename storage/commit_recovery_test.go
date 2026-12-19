package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestSubmitLostResponseKeepsSignedBatch(t *testing.T) {
	for _, kind := range []CommitKind{CommitKindAddPieces, CommitKindCreateAndAdd} {
		for _, code := range []int{0, 201, 301, 302, 303, 307, 308, 400, 408, 503} {
			t.Run(fmt.Sprintf("%s/%d", kind, code), func(t *testing.T) {
				checkSubmitFailure(t, kind, code)
			})
		}
	}
}

func checkSubmitFailure(t *testing.T, kind CommitKind, code int) {
	t.Helper()
	pieces := compactTestPieces(t, 2)
	want := pieceCIDs(pieces)
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	var payload struct{ ExtraData string }
	requests := 0
	client, err := pdp.New(testProvider().ServiceURL, pdp.WithHTTPClient(&http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Body != nil {
				defer func() { _ = r.Body.Close() }()
			}
			requests++
			if requests > 1 {
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				return nil, err
			}
			if code == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return &http.Response{
				StatusCode: code, Body: http.NoBody,
				Header: http.Header{"Location": {"?next=/" + chainCheckTx}},
			}, nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	onSubmitted := func(CommitSubmission) { t.Error("reported a submission without a handle") }
	var sub *CommitSubmission
	if kind == CommitKindCreateAndAdd {
		sub, err = mustWritableProviderContext(t, client).SubmitCreateAndAdd(t.Context(), CreateAndAddRequest{
			Pieces: pieces, ClientDataSetID: new(ref.ClientDataSetID()), OnSubmitted: onSubmitted,
		})
	} else {
		sub, err = mustWritableDataSetContext(t, client, ref).SubmitCommit(t.Context(), CommitRequest{Pieces: pieces, OnSubmitted: onSubmitted})
	}
	if requests != 1 || sub != nil {
		t.Fatalf("submission=%+v requests=%d error=%v, want one request and no handle", sub, requests, err)
	}
	switch code {
	case 0:
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("error=%v, want unexpected EOF", err)
		}
	case http.StatusCreated:
		if !errors.Is(err, pdp.ErrLocationHeader) {
			t.Fatalf("error=%v, want invalid Location", err)
		}
	default:
		if resp, ok := errors.AsType[*pdp.HTTPError](err); !ok || resp.StatusCode != code {
			t.Fatalf("error=%v, want HTTP %d", err, code)
		}
	}
	recovery, ok := errors.AsType[*CommitRecoveryError](err)
	if code == http.StatusBadRequest {
		if ok {
			t.Fatalf("unexpected recovery snapshot after rejection: %v", err)
		}
		return
	}
	if !ok || recovery.Submission() != nil {
		t.Fatalf("error=%v, want a recovery snapshot without a handle", err)
	}
	if recovery.Kind() != kind || recovery.Identity() != serviceTestIdentity() || !recovery.ProviderID().Equal(ref.ProviderID()) {
		t.Fatalf("unexpected target: %+v", recovery)
	}
	if kind == CommitKindCreateAndAdd {
		if recovery.DataSet() != nil || recovery.ClientDataSetID() == nil || !recovery.ClientDataSetID().Equal(ref.ClientDataSetID()) {
			t.Fatalf("unexpected create target: %+v", recovery)
		}
	} else if recovery.ClientDataSetID() != nil || recovery.DataSet() == nil || !recovery.DataSet().Equal(ref) {
		t.Fatalf("unexpected append target: %+v", recovery)
	}
	nonce := signedAddPiecesNonce(t, kind == CommitKindCreateAndAdd, common.FromHex(payload.ExtraData))
	pieces[0].PieceCID = cid.Undef
	if recovery.Nonce() == nil || recovery.Nonce().Big().Cmp(nonce) != 0 || !slices.Equal(recovery.PieceCIDs(), want) {
		t.Fatalf("nonce=%v pieces=%v, want %v %v", recovery.Nonce(), recovery.PieceCIDs(), nonce, want)
	}
}

func TestSubmitCommitRecoveryBoundaries(t *testing.T) {
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	client := &fakePDPProviderClient{}
	target := mustWritableDataSetContext(t, client, ref)
	req := CommitRequest{Pieces: compactTestPieces(t, 1)}
	for _, tc := range []struct {
		req  CommitRequest
		want error
	}{
		{CommitRequest{}, ErrInvalidArgument},
		{req, &pdp.HTTPError{StatusCode: http.StatusBadRequest}},
		{req, pdp.ErrTxRejected},
	} {
		client.addPiecesFn = func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			if len(tc.req.Pieces) == 0 {
				t.Fatal("submitted an empty batch")
			}
			return nil, tc.want
		}
		_, err := target.SubmitCommit(t.Context(), tc.req)
		if _, ok := errors.AsType[*CommitRecoveryError](err); ok || !errors.Is(err, tc.want) {
			t.Fatalf("error=%v, want %v without a recovery snapshot", err, tc.want)
		}
	}
	client.addPiecesFn = func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
		return &pdp.AddPiecesResult{TxHash: common.HexToHash(chainCheckTx), StatusURL: "https://another.example/status"}, nil
	}
	req.ExtraData = []byte{1}
	_, err := target.SubmitCommit(t.Context(), req)
	recovery, ok := errors.AsType[*CommitRecoveryError](err)
	if !ok || !errors.Is(err, pdp.ErrStatusURLOrigin) || recovery.Nonce() != nil || recovery.Submission() != nil {
		t.Fatalf("error=%v, want a snapshot without a nonce or a provider handle", err)
	}
}

func TestCommitConflictKeepsValidatedHandle(t *testing.T) {
	pieces := compactTestPieces(t, 2)
	tx := common.HexToHash(chainCheckTx)
	clientID := types.NewBigInt(7)
	for _, kind := range []CommitKind{CommitKindAddPieces, CommitKindCreateAndAdd} {
		t.Run(string(kind), func(t *testing.T) {
			reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, 8, 9)}
			client := &fakePDPProviderClient{
				addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
					return &pdp.AddPiecesResult{TxHash: tx, StatusURL: chainCheckStatusURL()}, nil
				},
				createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
					return &pdp.CreateDataSetResult{TxHash: tx, StatusURL: "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx}, nil
				},
				waitForAddedFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
					return confirmedAddStatus(tx, 18, 19), nil
				},
			}
			client.waitForCreateAndAddFn = client.waitForAddedFn
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var result *CommitResult
			var err error
			if kind == CommitKindCreateAndAdd {
				reader.info = &warmstorage.DataSetInfo{DataSetID: types.NewBigInt(42), Payer: testPayer(), ProviderID: testProvider().ID, ClientDataSetID: clientID}
				target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
				result, err = target.CreateAndAdd(ctx, CreateAndAddRequest{Pieces: pieces, ClientDataSetID: &clientID})
			} else {
				result, err = chainCheckDataSetContext(t, client, reader).Commit(ctx, CommitRequest{Pieces: pieces})
			}
			recovery, ok := errors.AsType[*CommitRecoveryError](err)
			if result != nil || !ok || !errors.Is(err, ErrDataSetCorrelationConflict) {
				t.Fatalf("result=%+v error=%v, want a conflict with its handle", result, err)
			}
			sub := recovery.Submission()
			if sub == nil || sub.Nonce == nil || sub.TransactionID != chainCheckTx || sub.StatusURL == "" {
				t.Fatalf("missing submission details: %+v", sub)
			}
			nonce := *sub.Nonce
			sub.PieceCIDs[0] = cid.Undef
			*sub.Nonce = types.BigInt{}
			again := recovery.Submission()
			if !again.Nonce.Equal(nonce) || !slices.Equal(again.PieceCIDs, pieceCIDs(pieces)) {
				t.Fatalf("invalid or shared submission: %+v", again)
			}
		})
	}
}

func TestUnbatchedUploadCanceledWhileSubmitting(t *testing.T) {
	data := bytes.Repeat([]byte("pi"), 128)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	target := chainCheckUploadTarget(t, data, &fakeFWSSDataSetReader{}, nil, nil)
	target.core.client.(*fakePDPProviderClient).addPiecesFn = func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
		cancel()
		return nil, ctx.Err()
	}
	result, err := target.Upload(ctx, bytes.NewReader(data), nil)
	commit, ok := errors.AsType[*CommitError](err)
	if result != nil || !ok || !errors.Is(err, context.Canceled) || len(commit.FailedAttempts) != 1 {
		t.Fatalf("result=%+v error=%v, want a canceled commit", result, err)
	}
	attempt := commit.FailedAttempts[0]
	recovery, ok := errors.AsType[*CommitRecoveryError](attempt.Err)
	if !ok || attempt.Submission != nil || recovery.Nonce() == nil || !slices.Equal(recovery.PieceCIDs(), []cid.Cid{commit.PieceCID}) {
		t.Fatalf("missing recovery information: %+v", attempt)
	}
}
