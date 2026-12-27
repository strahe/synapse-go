package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/internal/fwssrecovery"
	ityped "github.com/strahe/synapse-go/internal/typeddata"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestProviderContextSubmitCreateAndAddUsesRequestedClientDataSetIDInBothSignatures(t *testing.T) {
	maxValue := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	requested, err := types.BigIntFromBig(maxValue)
	if err != nil {
		t.Fatalf("BigIntFromBig: %v", err)
	}
	want := requested.Copy()
	pieceInfo := mustPieceInfo(t)
	storageSigner := mustTestSigner(t)
	var submittedExtraData []byte
	client := &fakePDPProviderClient{
		createAndAddFn: func(_ context.Context, recordKeeper common.Address, _ []pdp.AddPieceInput, extraData []byte) (*pdp.CreateDataSetResult, error) {
			if recordKeeper != testRecordKeeper() {
				t.Fatalf("recordKeeper=%s want %s", recordKeeper, testRecordKeeper())
			}
			submittedExtraData = append([]byte(nil), extraData...)
			requested = types.NewBigInt(9)
			return &pdp.CreateDataSetResult{
				TxHash:    common.HexToHash("0x1234"),
				StatusURL: "https://sp.example.com/status/create",
			}, nil
		},
	}
	ctx, err := newProviderContext(
		testProvider(),
		client,
		storageSigner,
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
	)
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}

	submission, err := ctx.SubmitCreateAndAdd(context.Background(), CreateAndAddRequest{
		Pieces:          []PieceInput{{PieceCID: pieceInfo.CIDv2}},
		ClientDataSetID: &requested,
	})
	if err != nil {
		t.Fatalf("SubmitCreateAndAdd: %v", err)
	}
	if submission.ClientDataSetID == nil || !submission.ClientDataSetID.Equal(want) {
		t.Fatalf("submission clientDataSetID=%v want %s", submission.ClientDataSetID, want.String())
	}
	if requested.Equal(want) {
		t.Fatal("test did not mutate the caller-owned input")
	}

	outer, err := createAndAddArgs.Unpack(submittedExtraData)
	if err != nil {
		t.Fatalf("unpack create-and-add: %v", err)
	}
	createValues, err := createDataSetArgs.Unpack(outer[0].([]byte))
	if err != nil {
		t.Fatalf("unpack create payload: %v", err)
	}
	if got := createValues[1].(*big.Int); got.Cmp(maxValue) != 0 {
		t.Fatalf("create clientDataSetID=%s want %s", got, maxValue)
	}
	domain := ityped.NewDomain(big.NewInt(314159), testRecordKeeper())
	createMessage := ityped.CreateDataSetMessage(
		want.Big(),
		testProvider().Payee,
		decodedMetadataEntries(createValues[2].([]string), createValues[3].([]string)),
	)
	if recovered := recoverRawTypedDataSigner(t, domain, "CreateDataSet", createMessage, createValues[4].([]byte)); recovered != storageSigner.EVMAddress() {
		t.Fatalf("CreateDataSet signer=%s want %s", recovered, storageSigner.EVMAddress())
	}

	addValues, err := addPiecesArgs.Unpack(outer[1].([]byte))
	if err != nil {
		t.Fatalf("unpack add payload: %v", err)
	}
	addMessage, err := ityped.AddPiecesMessage(
		want.Big(),
		addValues[0].(*big.Int),
		[]cid.Cid{pieceInfo.CIDv2},
		nil,
	)
	if err != nil {
		t.Fatalf("build AddPieces message: %v", err)
	}
	if recovered := recoverRawTypedDataSigner(t, domain, "AddPieces", addMessage, addValues[3].([]byte)); recovered != storageSigner.EVMAddress() {
		t.Fatalf("AddPieces signer=%s want %s", recovered, storageSigner.EVMAddress())
	}
}

func TestProviderContextRecoversAmbiguousCreateWithoutSecondPOST(t *testing.T) {
	type handledRequest struct {
		body []byte
		err  error
	}
	requests := make(chan handledRequest, 1)
	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		postCalls.Add(1)
		body, err := io.ReadAll(request.Body)
		if err == nil && (request.Method != http.MethodPost || request.URL.Path != "/pdp/data-sets") {
			err = fmt.Errorf("request=%s %s", request.Method, request.URL.Path)
		}
		requests <- handledRequest{body: body, err: err}
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()

	provider := testProvider()
	provider.ServiceURL = server.URL
	pdpClient, err := pdp.New(server.URL, pdp.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatalf("pdp.New: %v", err)
	}
	storageSigner := mustTestSigner(t)
	creator, err := NewProviderContext(
		provider,
		pdpClient,
		storageSigner,
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
	)
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}
	clientDataSetID := types.NewBigInt(0)
	savedProviderID := creator.ProviderID()
	savedIdentity := creator.ContextIdentity()

	_, err = creator.CreateDataSet(context.Background(), &CreateDataSetOptions{ClientDataSetID: &clientDataSetID})
	if err == nil {
		t.Fatal("CreateDataSet succeeded after the provider aborted its response")
	}
	handled := <-requests
	if handled.err != nil {
		t.Fatalf("provider did not receive expected create request: %v", handled.err)
	}
	if postCalls.Load() != 1 {
		t.Fatalf("POST calls=%d want 1", postCalls.Load())
	}
	var request pdp.CreateDataSetRequest
	if err := json.Unmarshal(handled.body, &request); err != nil {
		t.Fatalf("decode create request: %v", err)
	}
	if request.RecordKeeper != testRecordKeeper() {
		t.Fatalf("recordKeeper=%s want %s", request.RecordKeeper, testRecordKeeper())
	}
	extraData, err := hexutil.Decode(request.ExtraData)
	if err != nil {
		t.Fatalf("decode extraData: %v", err)
	}
	createValues, err := createDataSetArgs.Unpack(extraData)
	if err != nil {
		t.Fatalf("unpack create payload: %v", err)
	}
	if createValues[0].(common.Address) != testPayer() || createValues[1].(*big.Int).Sign() != 0 {
		t.Fatalf("create identity=%v", createValues[:2])
	}
	createMessage := ityped.CreateDataSetMessage(
		clientDataSetID.Big(),
		provider.Payee,
		decodedMetadataEntries(createValues[2].([]string), createValues[3].([]string)),
	)
	domain := ityped.NewDomain(savedIdentity.ChainID.BigInt(), savedIdentity.RecordKeeper)
	if recovered := recoverRawTypedDataSigner(t, domain, "CreateDataSet", createMessage, createValues[4].([]byte)); recovered != storageSigner.EVMAddress() {
		t.Fatalf("CreateDataSet signer=%s want %s", recovered, storageSigner.EVMAddress())
	}

	dataSetID := types.NewBigInt(42)
	reader := &fakeFWSSDataSetReader{}
	reader.findFn = func(context.Context, common.Address, types.BigInt) (*warmstorage.DataSetInfo, error) {
		if reader.findCalls == 1 {
			return nil, fmt.Errorf("chain state not visible: %w", warmstorage.ErrNotFound)
		}
		return matchingRecoveryDataSetInfo(provider, dataSetID, clientDataSetID), nil
	}
	fresh, err := NewProviderContext(
		provider,
		pdpClient,
		nil,
		WithPayer(savedIdentity.Payer),
		WithRecordKeeper(savedIdentity.RecordKeeper),
		WithChainID(savedIdentity.ChainID),
		WithFWSSDataSetReader(reader),
	)
	if err != nil {
		t.Fatalf("rebuild ProviderContext: %v", err)
	}
	if !fresh.ProviderID().Equal(savedProviderID) || fresh.ContextIdentity() != savedIdentity {
		t.Fatalf("rebuilt context identity changed: provider=%s identity=%+v", fresh.ProviderID().String(), fresh.ContextIdentity())
	}

	ref, found, err := fresh.FindDataSetByClientDataSetID(context.Background(), clientDataSetID)
	if err != nil || found {
		t.Fatalf("first Find=(%+v, %t, %v), want unknown", ref, found, err)
	}
	ref, found, err = fresh.FindDataSetByClientDataSetID(context.Background(), clientDataSetID)
	if err != nil || !found {
		t.Fatalf("second Find=(%+v, %t, %v), want found", ref, found, err)
	}
	if !ref.ProviderID().Equal(savedProviderID) || !ref.DataSetID().Equal(dataSetID) || !ref.ClientDataSetID().Equal(clientDataSetID) {
		t.Fatalf("recovered ref=%+v", ref)
	}
	if _, bound := fresh.DataSetRef(); bound {
		t.Fatal("FindDataSetByClientDataSetID bound the ProviderContext")
	}
	if postCalls.Load() != 1 {
		t.Fatalf("recovery performed a second POST: calls=%d", postCalls.Load())
	}
}

func TestProviderContextFindDataSetByClientDataSetIDRejectsStableIdentityConflicts(t *testing.T) {
	clientDataSetID := types.NewBigInt(7)
	dataSetID := types.NewBigInt(42)
	tests := []struct {
		name   string
		mutate func(*warmstorage.DataSetInfo) *warmstorage.DataSetInfo
	}{
		{name: "nil record", mutate: func(*warmstorage.DataSetInfo) *warmstorage.DataSetInfo { return nil }},
		{name: "zero data set ID", mutate: func(info *warmstorage.DataSetInfo) *warmstorage.DataSetInfo {
			info.DataSetID = types.BigInt{}
			return info
		}},
		{name: "wrong payer", mutate: func(info *warmstorage.DataSetInfo) *warmstorage.DataSetInfo {
			info.Payer = common.HexToAddress("0x9999")
			return info
		}},
		{name: "wrong client ID", mutate: func(info *warmstorage.DataSetInfo) *warmstorage.DataSetInfo {
			info.ClientDataSetID = types.NewBigInt(8)
			return info
		}},
		{name: "wrong provider ID", mutate: func(info *warmstorage.DataSetInfo) *warmstorage.DataSetInfo {
			info.ProviderID = types.NewBigInt(2)
			return info
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := testProvider()
			info := matchingRecoveryDataSetInfo(provider, dataSetID, clientDataSetID)
			returned := test.mutate(info)
			reader := &fakeFWSSDataSetReader{findInfo: returned}
			ctx := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))

			_, found, err := ctx.FindDataSetByClientDataSetID(context.Background(), clientDataSetID)
			if !errors.Is(err, ErrDataSetCorrelationConflict) || found {
				t.Fatalf("Find found=%t error=%v want stable correlation conflict", found, err)
			}
			if consumedClientDataSetID(err, testPayer(), clientDataSetID) {
				t.Fatal("invalid reader response treated as a consumed ID")
			}
			if reader.findCalls != 2 {
				t.Fatalf("reader calls=%d want initial read plus one confirmation", reader.findCalls)
			}
		})
	}
}

func TestProviderContextFindDataSetByClientDataSetIDMatchesFormerWorker(t *testing.T) {
	provider := testProvider()
	clientDataSetID := types.NewBigInt(7)
	dataSetID := types.NewBigInt(42)
	info := matchingRecoveryDataSetInfo(provider, dataSetID, clientDataSetID)
	info.ServiceProvider = common.HexToAddress("0x8888")
	reader := &fakeFWSSDataSetReader{findInfo: info}
	ctx := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))

	ref, found, err := ctx.FindDataSetByClientDataSetID(context.Background(), clientDataSetID)
	if err != nil || !found {
		t.Fatalf("Find=(%+v, %t, %v), want the data set created by a former worker", ref, found, err)
	}
	if !ref.ProviderID().Equal(provider.ID) || !ref.DataSetID().Equal(dataSetID) || !ref.ClientDataSetID().Equal(clientDataSetID) {
		t.Fatalf("recovered ref=%+v", ref)
	}
	if reader.findCalls != 1 {
		t.Fatalf("reader calls=%d want 1", reader.findCalls)
	}
}

func TestProviderContextFindDataSetByClientDataSetIDTreatsChangedStateAsUnknown(t *testing.T) {
	clientDataSetID := types.NewBigInt(7)
	wrong := matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), clientDataSetID)
	wrong.ProviderID = types.NewBigInt(2)
	consumed := &fwssrecovery.ConsumedClientDataSetIDError{Payer: testPayer(), ID: clientDataSetID, Err: ErrDataSetCorrelationConflict}
	for _, tc := range []struct {
		name      string
		next      *warmstorage.DataSetInfo
		err       error
		wantCalls int
	}{
		{"disappeared", nil, fmt.Errorf("mapping changed: %w", warmstorage.ErrNotFound), 2},
		{"different record", matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(43), clientDataSetID), nil, 2},
		{"changed mapping", nil, errors.Join(warmstorage.ErrNotFound, fwssrecovery.ErrMappingChanged), 1},
		{"record and not found", wrong, warmstorage.ErrNotFound, 1},
		{"record then consumed", nil, consumed, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeFWSSDataSetReader{}
			reader.findFn = func(context.Context, common.Address, types.BigInt) (*warmstorage.DataSetInfo, error) {
				if tc.wantCalls == 2 && reader.findCalls%2 == 1 {
					return wrong, nil
				}
				return tc.next, tc.err
			}
			target := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
			_, found, err := target.FindDataSetByClientDataSetID(t.Context(), clientDataSetID)
			if err != nil || found || reader.findCalls != tc.wantCalls {
				t.Fatalf("poll found=%t error=%v calls=%d, want unknown after %d reads", found, err, reader.findCalls, tc.wantCalls)
			}
			_, found, err = target.findDataSetByClientDataSetID(t.Context(), clientDataSetID)
			if found || !errors.Is(err, ErrDataSetCorrelationConflict) || consumedClientDataSetID(err, testPayer(), clientDataSetID) {
				t.Fatalf("shared lookup found=%t error=%v, want unresolved conflict", found, err)
			}
		})
	}
}

func TestConsumedClientDataSetIDRequiresMatchingChainEvidence(t *testing.T) {
	payer, id := testPayer(), types.NewBigInt(7)
	err := fmt.Errorf("lookup: %w", &fwssrecovery.ConsumedClientDataSetIDError{
		Payer: payer, ID: id, Err: ErrDataSetCorrelationConflict,
	})
	if !consumedClientDataSetID(err, payer, id) {
		t.Fatal("wrapped consumption evidence was lost")
	}
	if consumedClientDataSetID(errors.Join(err, ErrDataSetCorrelationConflict), payer, id) ||
		consumedClientDataSetID(errors.Join(err, io.ErrUnexpectedEOF), payer, id) ||
		consumedClientDataSetID(err, common.Address{1}, id) || consumedClientDataSetID(err, payer, types.NewBigInt(8)) ||
		consumedClientDataSetID(ErrDataSetCorrelationConflict, payer, id) {
		t.Fatal("unrelated conflict treated as a consumed ID")
	}
}

func TestProviderContextFindDataSetByClientDataSetIDPropagatesReadErrorsAndCancellation(t *testing.T) {
	t.Run("read error", func(t *testing.T) {
		readErr := errors.New("rpc unavailable")
		reader := &fakeFWSSDataSetReader{findErr: readErr}
		ctx := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))

		_, _, err := ctx.FindDataSetByClientDataSetID(context.Background(), types.NewBigInt(7))
		if !errors.Is(err, readErr) {
			t.Fatalf("error=%v want wrapped read error", err)
		}
	})

	t.Run("pre-canceled context", func(t *testing.T) {
		reader := &fakeFWSSDataSetReader{}
		ctx := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
		canceled, cancel := context.WithCancel(context.Background())
		cancel()

		_, _, err := ctx.FindDataSetByClientDataSetID(canceled, types.NewBigInt(7))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error=%v want context.Canceled", err)
		}
		if reader.findCalls != 0 {
			t.Fatalf("reader calls=%d want 0", reader.findCalls)
		}
	})
}

func matchingRecoveryDataSetInfo(provider Provider, dataSetID, clientDataSetID types.BigInt) *warmstorage.DataSetInfo {
	return &warmstorage.DataSetInfo{
		DataSetID:       dataSetID,
		Payer:           testPayer(),
		ServiceProvider: provider.ServiceProvider,
		ClientDataSetID: clientDataSetID,
		ProviderID:      provider.ID,
	}
}
