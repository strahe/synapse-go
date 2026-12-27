package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/internal/testutil"
	ityped "github.com/strahe/synapse-go/internal/typeddata"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/types"
)

func mustPieceInfo(t *testing.T) piece.PieceInfo {
	t.Helper()
	info, err := piece.CalculateFromBytes(bytes.Repeat([]byte("pi"), 128))
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}
	return info
}

func mustTestSigner(t *testing.T) signer.StorageSigner {
	t.Helper()
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	s, err := signer.NewSecp256k1Signer(key)
	if err != nil {
		t.Fatalf("NewSecp256k1Signer: %v", err)
	}
	return s
}

type storageSignerOnly struct {
	inner signer.StorageSigner
}

var _ signer.StorageSigner = (*storageSignerOnly)(nil)

func (s *storageSignerOnly) EVMAddress() common.Address { return s.inner.EVMAddress() }

func (s *storageSignerOnly) SignHash(hash []byte) ([]byte, error) {
	return s.inner.SignHash(hash)
}

type trackingStorageSigner struct {
	inner signer.StorageSigner
	calls int
}

func (s *trackingStorageSigner) EVMAddress() common.Address { return s.inner.EVMAddress() }

func (s *trackingStorageSigner) SignHash(hash []byte) ([]byte, error) {
	s.calls++
	return s.inner.SignHash(hash)
}

func recoverRawTypedDataSigner(t *testing.T, domain apitypes.TypedDataDomain, primaryType string, message apitypes.TypedDataMessage, signature []byte) common.Address {
	t.Helper()
	typedData := apitypes.TypedData{
		Types:       ityped.Types,
		PrimaryType: primaryType,
		Domain:      domain,
		Message:     message,
	}
	domainSeparator, err := typedData.HashStruct("EIP712Domain", typedData.Domain.Map())
	if err != nil {
		t.Fatalf("hash EIP-712 domain: %v", err)
	}
	messageHash, err := typedData.HashStruct(primaryType, message)
	if err != nil {
		t.Fatalf("hash %s: %v", primaryType, err)
	}
	digest := ethcrypto.Keccak256(append(append([]byte{0x19, 0x01}, domainSeparator...), messageHash...))
	if len(signature) != 65 {
		t.Fatalf("signature length=%d want 65", len(signature))
	}
	recoverySignature := append([]byte(nil), signature...)
	if recoverySignature[64] >= 27 {
		recoverySignature[64] -= 27
	}
	publicKey, err := ethcrypto.SigToPub(digest, recoverySignature)
	if err != nil {
		t.Fatalf("recover %s signer: %v", primaryType, err)
	}
	return ethcrypto.PubkeyToAddress(*publicKey)
}

func decodedMetadataEntries(keys, values []string) []ityped.MetadataEntry {
	entries := make([]ityped.MetadataEntry, len(keys))
	for i := range keys {
		entries[i] = ityped.MetadataEntry{Key: keys[i], Value: values[i]}
	}
	return entries
}

type fakeDataSetValidator struct {
	err   error
	calls []types.BigInt
}

func (v *fakeDataSetValidator) ValidateDataSet(_ context.Context, dataSetID types.BigInt) error {
	v.calls = append(v.calls, copyBigInt(dataSetID))
	return v.err
}

func testProvider() Provider {
	return Provider{
		ID:              types.NewBigInt(1),
		ServiceURL:      "https://sp.example.com",
		ServiceProvider: common.HexToAddress("0x1001"),
		Payee:           common.HexToAddress("0x2002"),
	}
}

func testPayer() common.Address {
	return common.HexToAddress("0x3003")
}

func testRecordKeeper() common.Address {
	return common.HexToAddress("0x4004")
}

func testDataSetRef(dataSetID, clientDataSetID types.BigInt) DataSetRef {
	ref, _ := NewDataSetRef(testProvider().ID, dataSetID, clientDataSetID)
	return ref
}

func mustProviderContext(t *testing.T, client pdpProviderClient, opts ...ContextOption) *ProviderContext {
	t.Helper()
	c, err := newProviderContext(testProvider(), client, mustTestSigner(t), opts...)
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}
	return c
}

func mustWritableProviderContext(t *testing.T, client pdpProviderClient, opts ...ContextOption) *ProviderContext {
	t.Helper()
	base := []ContextOption{
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
	}
	return mustProviderContext(t, client, append(base, opts...)...)
}

func mustDataSetContext(t *testing.T, client pdpProviderClient, ref DataSetRef, opts ...ContextOption) *DataSetContext {
	t.Helper()
	provider := mustProviderContext(t, client, opts...)
	c, err := provider.bindSnapshot(ref, provider.DataSetMetadata(), dataSetBinding{payer: testPayer()})
	if err != nil {
		t.Fatalf("NewDataSetContext: %v", err)
	}
	return c
}

func mustWritableDataSetContext(t *testing.T, client pdpProviderClient, ref DataSetRef, opts ...ContextOption) *DataSetContext {
	t.Helper()
	base := []ContextOption{
		WithFWSSDataSetReader(defaultTermsReader{ref: ref}),
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
	}
	return mustDataSetContext(t, client, ref, append(base, opts...)...)
}

func newTestContextForSelection(t *testing.T, provider Provider, factoryOpts ContextFactoryOptions, client pdpProviderClient, opts ...ContextOption) (*ProviderContext, error) {
	t.Helper()
	opts = append(opts, WithDataSetMetadata(factoryOpts.DataSetMetadata), WithCDN(factoryOpts.WithCDN), WithLegacyPieceStorageIDLimit(factoryOpts.LegacyPieceStorageIDLimit))
	return newProviderContext(provider, client, mustTestSigner(t), opts...)
}

type fakePDPProviderClient struct {
	checkRestrictedFn     func(context.Context) error
	uploadStreamingFn     func(context.Context, io.Reader, pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error)
	downloadPieceFn       func(context.Context, cid.Cid) (io.ReadCloser, int64, error)
	waitForPieceFn        func(context.Context, cid.Cid, time.Duration) error
	pullPiecesFn          func(context.Context, pdp.PullRequest) (*pdp.PullResult, error)
	waitForPullFn         func(context.Context, pdp.PullRequest) (*pdp.PullResult, error)
	waitForPullWithCbFn   func(context.Context, pdp.PullRequest, func(*pdp.PullResult)) (*pdp.PullResult, error)
	addPiecesFn           func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error)
	getAddedFn            func(context.Context, string) (*pdp.AddPiecesStatus, error)
	waitForAddedFn        func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error)
	createDataSetFn       func(context.Context, common.Address, []byte) (*pdp.CreateDataSetResult, error)
	getCreatedFn          func(context.Context, string) (*pdp.CreateDataSetStatus, error)
	waitForCreatedFn      func(context.Context, string, time.Duration) (*pdp.CreateDataSetStatus, error)
	createAndAddFn        func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error)
	getCreateAndAddFn     func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error)
	waitForCreateAndAddFn func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error)
	scheduleDeletionsFn   func(context.Context, types.BigInt, []types.BigInt, []byte) (common.Hash, error)
	terminateServiceFn    func(context.Context, pdp.TerminateServiceRequest) (*pdp.TerminateServiceResult, error)
	waitTerminateFn       func(context.Context, types.BigInt, time.Duration, func(common.Hash), ...pdp.WaitForTerminateServiceOption) (*pdp.TerminateServiceStatus, error)
}

func (f *fakePDPProviderClient) CheckRestrictedSupport(ctx context.Context) error {
	if f.checkRestrictedFn == nil {
		return errors.New("unexpected restricted probe")
	}
	return f.checkRestrictedFn(ctx)
}

func (f *fakePDPProviderClient) UploadPieceStreaming(ctx context.Context, r io.Reader, opts pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
	if f.uploadStreamingFn == nil {
		return nil, errors.New("unexpected UploadPieceStreaming")
	}
	return f.uploadStreamingFn(ctx, r, opts)
}

func (f *fakePDPProviderClient) DownloadPiece(ctx context.Context, pieceCID cid.Cid) (io.ReadCloser, int64, error) {
	if f.downloadPieceFn == nil {
		return nil, 0, errors.New("unexpected DownloadPiece")
	}
	return f.downloadPieceFn(ctx, pieceCID)
}

func (f *fakePDPProviderClient) DownloadPieceWithAuthorization(context.Context, cid.Cid, AuthorizeFunc) (io.ReadCloser, int64, error) {
	return nil, 0, errors.New("unexpected DownloadPieceWithAuthorization")
}

func (f *fakePDPProviderClient) WaitForPieceParked(ctx context.Context, pieceCID cid.Cid, pollInterval time.Duration) error {
	if f.waitForPieceFn == nil {
		return errors.New("unexpected WaitForPieceParked")
	}
	return f.waitForPieceFn(ctx, pieceCID, pollInterval)
}

func (f *fakePDPProviderClient) PullPieces(ctx context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
	if f.pullPiecesFn == nil {
		return nil, errors.New("unexpected PullPieces")
	}
	return f.pullPiecesFn(ctx, req)
}

func (f *fakePDPProviderClient) PullPiecesWithAuthorization(context.Context, pdp.PullRequest, AuthorizeFunc) (*pdp.PullResult, error) {
	return nil, errors.New("unexpected PullPiecesWithAuthorization")
}

// completePullResult reports every requested piece as complete.
func completePullResult(req pdp.PullRequest) *pdp.PullResult {
	res := &pdp.PullResult{Status: pdp.PullStatusComplete}
	for _, piece := range req.Pieces {
		res.Pieces = append(res.Pieces, pdp.PullPieceStatus{PieceCID: piece.PieceCID.String(), Status: pdp.PullStatusComplete})
	}
	return res
}

func (f *fakePDPProviderClient) WaitForPullComplete(ctx context.Context, req pdp.PullRequest, pollInterval time.Duration, cb func(*pdp.PullResult)) (*pdp.PullResult, error) {
	if f.waitForPullWithCbFn != nil {
		return f.waitForPullWithCbFn(ctx, req, cb)
	}
	if f.waitForPullFn == nil {
		return nil, errors.New("unexpected WaitForPullComplete")
	}
	return f.waitForPullFn(ctx, req)
}

func (f *fakePDPProviderClient) WaitForPullCompleteWithAuthorization(context.Context, pdp.PullRequest, time.Duration, func(*pdp.PullResult), AuthorizeFunc) (*pdp.PullResult, error) {
	return nil, errors.New("unexpected WaitForPullCompleteWithAuthorization")
}

func (f *fakePDPProviderClient) AddPieces(ctx context.Context, dataSetID types.BigInt, pieces []pdp.AddPieceInput, extraData []byte) (*pdp.AddPiecesResult, error) {
	if f.addPiecesFn == nil {
		return nil, errors.New("unexpected AddPieces")
	}
	return f.addPiecesFn(ctx, dataSetID, pieces, extraData)
}

func (f *fakePDPProviderClient) GetAddPiecesStatus(ctx context.Context, statusURL string) (*pdp.AddPiecesStatus, error) {
	if f.getAddedFn != nil {
		return f.getAddedFn(ctx, statusURL)
	}
	if f.waitForAddedFn != nil {
		status, err := f.waitForAddedFn(ctx, statusURL, 0)
		if status != nil {
			status = copyTestAddPiecesStatus(status)
			if status.PiecesAdded && status.PieceCount == 0 {
				status.PieceCount = len(status.ConfirmedPieceIDs)
			}
		}
		return status, err
	}
	return nil, errors.New("unexpected GetAddPiecesStatus")
}

func (f *fakePDPProviderClient) WaitForPiecesAdded(ctx context.Context, statusURL string, pollInterval time.Duration) (*pdp.AddPiecesStatus, error) {
	if f.waitForAddedFn == nil {
		return nil, errors.New("unexpected WaitForPiecesAdded")
	}
	return f.waitForAddedFn(ctx, statusURL, pollInterval)
}

func (f *fakePDPProviderClient) CreateDataSet(ctx context.Context, recordKeeper common.Address, extraData []byte) (*pdp.CreateDataSetResult, error) {
	if f.createDataSetFn == nil {
		return nil, errors.New("unexpected CreateDataSet")
	}
	return f.createDataSetFn(ctx, recordKeeper, extraData)
}

func (f *fakePDPProviderClient) GetDataSetCreationStatus(ctx context.Context, statusURL string) (*pdp.CreateDataSetStatus, error) {
	if f.getCreatedFn != nil {
		return f.getCreatedFn(ctx, statusURL)
	}
	if f.waitForCreatedFn != nil {
		return f.waitForCreatedFn(ctx, statusURL, 0)
	}
	return nil, errors.New("unexpected GetDataSetCreationStatus")
}

func (f *fakePDPProviderClient) WaitForDataSetCreated(ctx context.Context, statusURL string, pollInterval time.Duration) (*pdp.CreateDataSetStatus, error) {
	if f.waitForCreatedFn == nil {
		return nil, errors.New("unexpected WaitForDataSetCreated")
	}
	return f.waitForCreatedFn(ctx, statusURL, pollInterval)
}

func (f *fakePDPProviderClient) CreateDataSetAndAddPieces(ctx context.Context, recordKeeper common.Address, pieces []pdp.AddPieceInput, extraData []byte) (*pdp.CreateDataSetResult, error) {
	if f.createAndAddFn == nil {
		return nil, errors.New("unexpected CreateDataSetAndAddPieces")
	}
	return f.createAndAddFn(ctx, recordKeeper, pieces, extraData)
}

func (f *fakePDPProviderClient) GetCreateDataSetAndAddPiecesStatus(ctx context.Context, statusURL string) (*pdp.CreateAndAddPiecesStatus, error) {
	if f.getCreateAndAddFn != nil {
		return f.getCreateAndAddFn(ctx, statusURL)
	}
	if f.waitForCreateAndAddFn != nil {
		add, err := f.waitForCreateAndAddFn(ctx, statusURL, 0)
		if add == nil {
			return nil, err
		}
		add = copyTestAddPiecesStatus(add)
		if add.PiecesAdded && add.PieceCount == 0 {
			add.PieceCount = len(add.ConfirmedPieceIDs)
		}
		dataSetID := add.DataSetID.Copy()
		return &pdp.CreateAndAddPiecesStatus{
			Create: &pdp.CreateDataSetStatus{
				CreateMessageHash: add.TxHash,
				TxStatus:          "confirmed",
				DataSetCreated:    true,
				OK:                new(true),
				DataSetID:         &dataSetID,
			},
			Add: add,
		}, err
	}
	return nil, errors.New("unexpected GetCreateDataSetAndAddPiecesStatus")
}

func copyTestAddPiecesStatus(in *pdp.AddPiecesStatus) *pdp.AddPiecesStatus {
	out := *in
	out.DataSetID = in.DataSetID.Copy()
	out.ConfirmedPieceIDs = copyBigInts(in.ConfirmedPieceIDs)
	return &out
}

func (f *fakePDPProviderClient) WaitForCreateDataSetAndAddPieces(ctx context.Context, statusURL string, pollInterval time.Duration) (*pdp.AddPiecesStatus, error) {
	if f.waitForCreateAndAddFn == nil {
		return nil, errors.New("unexpected WaitForCreateDataSetAndAddPieces")
	}
	return f.waitForCreateAndAddFn(ctx, statusURL, pollInterval)
}

func (f *fakePDPProviderClient) SchedulePieceDeletions(ctx context.Context, dataSetID types.BigInt, pieceIDs []types.BigInt, extraData []byte) (common.Hash, error) {
	if f.scheduleDeletionsFn == nil {
		return common.Hash{}, errors.New("unexpected SchedulePieceDeletions")
	}
	return f.scheduleDeletionsFn(ctx, dataSetID, pieceIDs, extraData)
}

func (f *fakePDPProviderClient) TerminateService(ctx context.Context, req pdp.TerminateServiceRequest) (*pdp.TerminateServiceResult, error) {
	if f.terminateServiceFn == nil {
		return nil, errors.New("unexpected TerminateService")
	}
	return f.terminateServiceFn(ctx, req)
}

func (f *fakePDPProviderClient) WaitForTerminateService(ctx context.Context, dataSetID types.BigInt, pollInterval time.Duration, onHash func(common.Hash), opts ...pdp.WaitForTerminateServiceOption) (*pdp.TerminateServiceStatus, error) {
	if f.waitTerminateFn == nil {
		return nil, errors.New("unexpected WaitForTerminateService")
	}
	return f.waitTerminateFn(ctx, dataSetID, pollInterval, onHash, opts...)
}

func TestDataSetContextConstructionAndDefensiveCopies(t *testing.T) {
	provider := testProvider()
	metadata := map[string]string{"job": "original"}
	providerCtx, err := newProviderContext(provider, &fakePDPProviderClient{}, mustTestSigner(t), WithDataSetMetadata(metadata))
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}
	provider.ID = types.NewBigInt(99)
	metadata["job"] = "mutated"
	if !providerCtx.ProviderID().Equal(testProvider().ID) || providerCtx.core.dataSetMetadata["job"] != "original" {
		t.Fatal("NewProviderContext retained mutable constructor inputs")
	}
	providerInfo := providerCtx.GetProviderInfo()
	providerInfo.ID = types.NewBigInt(100)
	if !providerCtx.ProviderID().Equal(testProvider().ID) {
		t.Fatal("GetProviderInfo exposed mutable provider state")
	}
	if _, ok := providerCtx.DataSetRef(); ok {
		t.Fatal("ProviderContext unexpectedly reports a data-set target")
	}
	metadataCopy := providerCtx.DataSetMetadata()
	metadataCopy["job"] = "changed"
	if providerCtx.DataSetMetadata()["job"] != "original" {
		t.Fatal("DataSetMetadata exposed mutable context state")
	}

	t.Run("provider mismatch", func(t *testing.T) {
		ref, err := NewDataSetRef(types.NewBigInt(2), types.NewBigInt(42), types.NewBigInt(7))
		if err != nil {
			t.Fatalf("NewDataSetRef: %v", err)
		}
		_, err = providerCtx.ForDataSet(ref)
		if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("ForDataSet error=%v", err)
		}
	})

	t.Run("zero data set", func(t *testing.T) {
		_, err := providerCtx.ForDataSet(testDataSetRef(types.BigInt{}, types.NewBigInt(7)))
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("ForDataSet error=%v, want ErrInvalidArgument", err)
		}
	})

	input := testDataSetRef(types.NewBigInt(42), types.BigInt{})
	dataSetCtx, err := providerCtx.ForDataSet(input)
	if err != nil {
		t.Fatalf("ForDataSet: %v", err)
	}
	input.providerID = types.NewBigInt(98)
	input.dataSetID = types.NewBigInt(99)
	input.clientDataSetID = types.NewBigInt(97)
	ref, ok := dataSetCtx.DataSetRef()
	if !ok || !ref.ProviderID().Equal(testProvider().ID) || !ref.DataSetID().Equal(types.NewBigInt(42)) || !ref.ClientDataSetID().IsZero() {
		t.Fatalf("DataSetRef()=(%+v, %t), want dataSetID 42 and legal zero clientDataSetID", ref, ok)
	}
	ref.providerID = types.NewBigInt(101)
	ref.dataSetID = types.NewBigInt(100)
	ref.clientDataSetID = types.NewBigInt(102)
	again, _ := dataSetCtx.DataSetRef()
	if !again.ProviderID().Equal(testProvider().ID) || !again.DataSetID().Equal(types.NewBigInt(42)) || !again.ClientDataSetID().IsZero() {
		t.Fatalf("DataSetRef mutated through returned copy: %+v", again)
	}
	dataSetMetadataCopy := dataSetCtx.DataSetMetadata()
	dataSetMetadataCopy["job"] = "changed again"
	if dataSetCtx.DataSetMetadata()["job"] != "original" {
		t.Fatal("DataSetMetadata exposed mutable DataSetContext state")
	}
	if _, ok := providerCtx.DataSetRef(); ok {
		t.Fatal("ForDataSet mutated its ProviderContext receiver")
	}

	logged := mustProviderContext(t, &fakePDPProviderClient{}, WithLogger(slog.New(slog.DiscardHandler)), WithCDN(true))
	dataSetLogged, err := logged.ForDataSet(testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)))
	if err != nil {
		t.Fatalf("ForDataSet: %v", err)
	}
	if logged.ServiceURL() != testProvider().ServiceURL || dataSetLogged.ServiceURL() != testProvider().ServiceURL {
		t.Fatalf("ServiceURL provider=%q data-set=%q", logged.ServiceURL(), dataSetLogged.ServiceURL())
	}
	if !logged.CDNEnabled() || !dataSetLogged.CDNEnabled() {
		t.Fatal("CDNEnabled should expose the configured CDN flag")
	}
	if dataSetLogged.GetProviderInfo().ServiceURL != testProvider().ServiceURL {
		t.Fatalf("GetProviderInfo=%+v", dataSetLogged.GetProviderInfo())
	}
	if !dataSetLogged.ClientDataSetID().Equal(types.NewBigInt(7)) || !dataSetLogged.DataSetID().Equal(types.NewBigInt(42)) {
		t.Fatalf("DataSetContext IDs dataSet=%s client=%s", dataSetLogged.DataSetID(), dataSetLogged.ClientDataSetID())
	}
	pieceCID := mustPieceInfo(t).CIDv2
	if logged.PieceURL(pieceCID) != logged.ServiceURL()+"/public/"+pieceCID.String() || dataSetLogged.PieceURL(pieceCID) != "" {
		t.Fatal("an offline binding must not infer the data set policy from the provider")
	}
}

func TestProviderContextForDataSetConcurrent(t *testing.T) {
	providerCtx := mustProviderContext(t, &fakePDPProviderClient{})
	const count = 32
	results := make(chan *DataSetContext, count)
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, err := providerCtx.ForDataSet(testDataSetRef(types.NewBigInt(uint64(i+1)), types.NewBigInt(uint64(i))))
			results <- ctx
			errs <- err
		}(i)
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("ForDataSet: %v", err)
		}
	}
	for result := range results {
		if result == nil {
			t.Fatal("ForDataSet returned nil context")
		}
	}
	if _, ok := providerCtx.DataSetRef(); ok {
		t.Fatal("concurrent ForDataSet calls mutated the source context")
	}
}

func TestContextCommitRoutesByConcreteTypeAndPreservesExtraData(t *testing.T) {
	info := mustPieceInfo(t)
	dataSetID := types.NewBigInt(42)
	extraData := []byte{0x01, 0x02, 0x03}
	var addCalls, createCalls int
	client := &fakePDPProviderClient{
		addPiecesFn: func(_ context.Context, got types.BigInt, _ []pdp.AddPieceInput, payload []byte) (*pdp.AddPiecesResult, error) {
			addCalls++
			if !got.Equal(dataSetID) {
				t.Fatalf("AddPieces dataSetID=%s want %s", got.String(), dataSetID.String())
			}
			if !bytes.Equal(payload, extraData) {
				t.Fatalf("AddPieces extraData=%x want %x", payload, extraData)
			}
			payload[0] = 0xff
			return &pdp.AddPiecesResult{TxHash: common.HexToHash("0x11"), StatusURL: "https://sp.example.com/add/1"}, nil
		},
		waitForAddedFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:            common.HexToHash("0x11"),
				DataSetID:         dataSetID,
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(8)},
			}, nil
		},
		createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
			createCalls++
			return &pdp.CreateDataSetResult{TxHash: common.HexToHash("0x22"), StatusURL: "https://sp.example.com/create/1"}, nil
		},
		waitForCreateAndAddFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:            common.HexToHash("0x22"),
				DataSetID:         types.NewBigInt(55),
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(9)},
			}, nil
		},
	}

	dataSetCtx := mustWritableDataSetContext(t, client, testDataSetRef(dataSetID, types.NewBigInt(7)))
	result, err := dataSetCtx.Commit(context.Background(), CommitRequest{
		Pieces:    []PieceInput{{PieceCID: info.CIDv2}},
		ExtraData: extraData,
	})
	if err != nil {
		t.Fatalf("DataSetContext.Commit: %v", err)
	}
	if result.IsNewDataSet || !result.DataSet.DataSetID().Equal(dataSetID) || addCalls != 1 || createCalls != 0 {
		t.Fatalf("data-set result=%+v addCalls=%d createCalls=%d", result, addCalls, createCalls)
	}
	if !bytes.Equal(extraData, []byte{0x01, 0x02, 0x03}) {
		t.Fatalf("caller ExtraData was mutated: %x", extraData)
	}

	providerCtx := mustWritableProviderContext(t, client)
	providerExtraData, err := providerCtx.PresignForCommit(context.Background(), []PieceInput{{PieceCID: info.CIDv2}})
	if err != nil {
		t.Fatalf("PresignForCommit: %v", err)
	}
	result, err = providerCtx.CreateAndAdd(context.Background(), CreateAndAddRequest{
		Pieces:    []PieceInput{{PieceCID: info.CIDv2}},
		ExtraData: providerExtraData,
	})
	if err != nil {
		t.Fatalf("ProviderContext.CreateAndAdd: %v", err)
	}
	if !result.IsNewDataSet || addCalls != 1 || createCalls != 1 {
		t.Fatalf("provider result=%+v addCalls=%d createCalls=%d", result, addCalls, createCalls)
	}
	if _, ok := providerCtx.DataSetRef(); ok {
		t.Fatal("successful create-and-add mutated ProviderContext")
	}
}

func TestDataSetContextCommitsEnterAddPiecesConcurrently(t *testing.T) {
	info := mustPieceInfo(t)
	dataSetID := types.NewBigInt(42)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	client := &fakePDPProviderClient{
		addPiecesFn: func(_ context.Context, _ types.BigInt, _ []pdp.AddPieceInput, _ []byte) (*pdp.AddPiecesResult, error) {
			entered <- struct{}{}
			<-release
			return &pdp.AddPiecesResult{TxHash: common.HexToHash("0x11"), StatusURL: "https://sp.example.com/add"}, nil
		},
		waitForAddedFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:            common.HexToHash("0x11"),
				DataSetID:         dataSetID,
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(1)},
			}, nil
		},
	}
	c := mustWritableDataSetContext(t, client, testDataSetRef(dataSetID, types.NewBigInt(7)))
	errCh := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := c.Commit(context.Background(), CommitRequest{
				Pieces: []PieceInput{{PieceCID: info.CIDv2}},
			})
			errCh <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("commits did not enter AddPieces concurrently")
		}
	}
	close(release)
	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("Commit: %v", err)
		}
	}
}

func TestProviderContextConcurrentCommitsCreateIndependently(t *testing.T) {
	info := mustPieceInfo(t)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	client := &fakePDPProviderClient{
		createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
			entered <- struct{}{}
			<-release
			return &pdp.CreateDataSetResult{TxHash: common.HexToHash("0x22"), StatusURL: "https://sp.example.com/create"}, nil
		},
		waitForCreateAndAddFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:            common.HexToHash("0x22"),
				DataSetID:         types.NewBigInt(55),
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(1)},
			}, nil
		},
	}
	c := mustWritableProviderContext(t, client)
	errCh := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := c.CreateAndAdd(context.Background(), CreateAndAddRequest{
				Pieces: []PieceInput{{PieceCID: info.CIDv2}},
			})
			errCh <- err
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("commits did not create independently")
		}
	}
	close(release)
	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("Commit: %v", err)
		}
	}
	if _, ok := c.DataSetRef(); ok {
		t.Fatal("concurrent commits mutated ProviderContext")
	}
}

func TestProviderContextCreateDataSetRecoversOriginalZeroClientDataSetIDForSigning(t *testing.T) {
	txHash := common.HexToHash("0x1234")
	confirmedTxHash := common.HexToHash("0x5678")
	dataSetID := types.NewBigInt(77)
	originalClientDataSetID := types.NewBigInt(0)
	storageSigner := mustTestSigner(t)
	client := &fakePDPProviderClient{
		createDataSetFn: func(_ context.Context, recordKeeper common.Address, extraData []byte) (*pdp.CreateDataSetResult, error) {
			if recordKeeper != testRecordKeeper() || len(extraData) == 0 {
				t.Fatalf("CreateDataSet recordKeeper=%s extraData=%x", recordKeeper, extraData)
			}
			values, err := createDataSetArgs.Unpack(extraData)
			if err != nil {
				t.Fatalf("unpack create payload: %v", err)
			}
			if values[1].(*big.Int).Sign() != 0 {
				t.Fatalf("submitted clientDataSetID=%s want explicit zero", values[1].(*big.Int))
			}
			return &pdp.CreateDataSetResult{TxHash: txHash, StatusURL: "https://sp.example.com/create/1234"}, nil
		},
		waitForCreatedFn: func(context.Context, string, time.Duration) (*pdp.CreateDataSetStatus, error) {
			id := copyBigInt(dataSetID)
			return &pdp.CreateDataSetStatus{CreateMessageHash: txHash, ConfirmedTxHash: confirmedTxHash, DataSetID: &id}, nil
		},
	}
	newContext := func() *ProviderContext {
		providerContext, err := newProviderContext(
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
		return providerContext
	}
	providerCtx := newContext()
	var submission CreateDataSetSubmission
	result, err := providerCtx.CreateDataSet(context.Background(), &CreateDataSetOptions{
		ClientDataSetID: &originalClientDataSetID,
		OnSubmitted:     func(got CreateDataSetSubmission) { submission = got },
	})
	if err != nil {
		t.Fatalf("CreateDataSet: %v", err)
	}
	if !submission.ProviderID.Equal(testProvider().ID) || !submission.ClientDataSetID.IsZero() {
		t.Fatalf("submission=%+v", submission)
	}
	if !result.DataSet.ProviderID().Equal(testProvider().ID) ||
		!result.DataSet.DataSetID().Equal(dataSetID) ||
		!result.DataSet.ClientDataSetID().Equal(submission.ClientDataSetID) ||
		result.ConfirmedTransactionID != confirmedTxHash.Hex() {
		t.Fatalf("result=%+v submission=%+v", result, submission)
	}
	if _, ok := providerCtx.DataSetRef(); ok {
		t.Fatal("CreateDataSet mutated ProviderContext")
	}

	fresh := newContext()
	recovered, err := fresh.WaitForDataSetCreated(
		context.Background(),
		submission.StatusURL,
		submission.ClientDataSetID,
	)
	if err != nil {
		t.Fatalf("WaitForDataSetCreated: %v", err)
	}
	if !recovered.DataSet.ProviderID().Equal(result.DataSet.ProviderID()) ||
		!recovered.DataSet.DataSetID().Equal(result.DataSet.DataSetID()) ||
		!recovered.DataSet.ClientDataSetID().Equal(result.DataSet.ClientDataSetID()) {
		t.Fatalf("recovered ref=%+v want %+v", recovered.DataSet, result.DataSet)
	}
	if _, ok := fresh.DataSetRef(); ok {
		t.Fatal("WaitForDataSetCreated mutated fresh ProviderContext")
	}
	bound, err := fresh.ForDataSet(recovered.DataSet)
	if err != nil {
		t.Fatalf("ForDataSet: %v", err)
	}
	if ref, ok := bound.DataSetRef(); !ok ||
		!ref.ProviderID().Equal(recovered.DataSet.ProviderID()) ||
		!ref.DataSetID().Equal(recovered.DataSet.DataSetID()) ||
		!ref.ClientDataSetID().Equal(recovered.DataSet.ClientDataSetID()) {
		t.Fatalf("bound ref=(%+v, %t) want %+v", ref, ok, recovered.DataSet)
	}
	pieceInfo := mustPieceInfo(t)
	payload, err := bound.PresignForCommit(context.Background(), []PieceInput{{PieceCID: pieceInfo.CIDv2}})
	if err != nil {
		t.Fatalf("PresignForCommit: %v", err)
	}
	values, err := addPiecesArgs.Unpack(payload)
	if err != nil {
		t.Fatalf("unpack add-pieces payload: %v", err)
	}
	message, err := ityped.AddPiecesMessage(
		originalClientDataSetID.Big(),
		values[0].(*big.Int),
		[]cid.Cid{pieceInfo.CIDv2},
		nil,
	)
	if err != nil {
		t.Fatalf("build AddPieces message: %v", err)
	}
	domain := ityped.NewDomain(big.NewInt(314159), testRecordKeeper())
	if recovered := recoverRawTypedDataSigner(t, domain, "AddPieces", message, values[3].([]byte)); recovered != storageSigner.EVMAddress() {
		t.Fatalf("AddPieces signer=%s want %s", recovered, storageSigner.EVMAddress())
	}
}

func TestProviderContextWaitForDataSetCreatedRejectsInvalidStatusURL(t *testing.T) {
	clientID := types.NewBigInt(7)
	tests := map[string]string{
		"empty status URL":        "",
		"relative status URL":     "/status",
		"cross-origin status URL": "https://other.example/status",
	}
	for name, statusURL := range tests {
		t.Run(name, func(t *testing.T) {
			waitCalls := 0
			client := &fakePDPProviderClient{
				waitForCreatedFn: func(context.Context, string, time.Duration) (*pdp.CreateDataSetStatus, error) {
					waitCalls++
					return nil, errors.New("wait should not be called")
				},
			}
			c := mustWritableProviderContext(t, client)
			_, err := c.WaitForDataSetCreated(context.Background(), statusURL, clientID)
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("WaitForDataSetCreated error=%v want ErrInvalidArgument", err)
			}
			if waitCalls != 0 {
				t.Fatalf("waitCalls=%d want 0", waitCalls)
			}
		})
	}
}

func TestDataSetContextCommitRejectsEndedAndValidatorFailuresBeforeAddPieces(t *testing.T) {
	info := mustPieceInfo(t)
	dataSetID := types.NewBigInt(42)
	want := errors.New("not live")

	t.Run("ended rail", func(t *testing.T) {
		addCalls := 0
		reader := &fakeFWSSDataSetReader{info: matchingRecoveryDataSetInfo(testProvider(), dataSetID, testID(7))}
		reader.info.PDPEndEpoch = 3778900
		client := &fakePDPProviderClient{
			addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
				addCalls++
				t.Fatal("AddPieces must not run for an ended data set")
				return nil, nil
			},
		}
		c := mustWritableDataSetContext(t, client, testDataSetRef(dataSetID, types.NewBigInt(7)), WithFWSSDataSetReader(reader))
		_, err := c.Commit(context.Background(), CommitRequest{Pieces: []PieceInput{{PieceCID: info.CIDv2}}})
		requireDataSetPDPPaymentTerminated(t, err, dataSetID, 3778900)
		if addCalls != 0 {
			t.Fatalf("addCalls=%d want 0", addCalls)
		}
		if reader.calls != 1 || !reader.gotID.Equal(dataSetID) {
			t.Fatalf("reader calls=%d gotID=%s", reader.calls, reader.gotID.String())
		}
	})

	t.Run("validator failure", func(t *testing.T) {
		addCalls := 0
		validator := &fakeDataSetValidator{err: want}
		client := &fakePDPProviderClient{
			addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
				addCalls++
				t.Fatal("AddPieces must not run after validator failure")
				return nil, nil
			},
		}
		c := mustWritableDataSetContext(t, client, testDataSetRef(dataSetID, types.NewBigInt(7)), WithDataSetValidator(validator))
		_, err := c.Commit(context.Background(), CommitRequest{Pieces: []PieceInput{{PieceCID: info.CIDv2}}})
		if !errors.Is(err, want) {
			t.Fatalf("Commit error=%v want %v", err, want)
		}
		if addCalls != 0 {
			t.Fatalf("addCalls=%d want 0", addCalls)
		}
		if len(validator.calls) != 1 || !validator.calls[0].Equal(dataSetID) {
			t.Fatalf("validator calls=%v", validator.calls)
		}
	})
}

func TestContextUploadRequiresSnapshotReaderBeforeStore(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	for _, tc := range []struct {
		name   string
		reader FWSSDataSetReader
	}{
		{"missing reader", nil},
		{"records only", struct{ FWSSDataSetReader }{defaultTermsReader{ref: ref}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer := &atomicStorageSigner{StorageSigner: mustTestSigner(t)}
			client := &fakePDPProviderClient{uploadStreamingFn: streamBatchTestPiece}
			provider, err := newProviderContext(testProvider(), client, signer,
				WithPayer(testPayer()), WithChainID(serviceTestIdentity().ChainID),
				WithRecordKeeper(testRecordKeeper()), WithFWSSDataSetReader(tc.reader))
			if err != nil {
				t.Fatal(err)
			}
			bound, err := provider.ForDataSet(ref)
			if err != nil {
				t.Fatal(err)
			}
			input := &readCountingReader{}
			if result, err := provider.Upload(t.Context(), input, nil); result != nil || !errors.Is(err, ErrUninitialized) {
				t.Fatalf("unbound upload: result=%v err=%v", result, err)
			}
			if result, err := bound.Upload(t.Context(), input, nil); result != nil || !errors.Is(err, ErrUninitialized) {
				t.Fatalf("offline binding: result=%v err=%v", result, err)
			}
			calc := &stubCostCalc{}
			svc := mustNewService(t, Options{CostCalculator: calc, FWSSDataSetReader: defaultTermsReader{}})
			for _, target := range []StorageContext{provider, bound} {
				if quote, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{127}, Contexts: []StorageContext{target}}); quote != nil || !errors.Is(err, ErrUninitialized) || len(calc.gotRefs) != 0 {
					t.Fatalf("Prepare(%T) = %+v, %v, want missing reader before pricing", target, quote, err)
				}
			}
			if input.reads != 0 || signer.calls.Load() != 0 {
				t.Fatalf("reads=%d signatures=%d, want none", input.reads, signer.calls.Load())
			}
		})
	}
}

func TestDataSetContextUploadRejectsEndedExistingDataSetBeforeStore(t *testing.T) {
	dataSetID := types.NewBigInt(13269)
	storeCalled := false
	reader := &fakeFWSSDataSetReader{info: matchingRecoveryDataSetInfo(testProvider(), dataSetID, testID(99))}
	reader.info.PDPEndEpoch = 3778900
	client := &fakePDPProviderClient{
		uploadStreamingFn: func(context.Context, io.Reader, pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
			storeCalled = true
			t.Fatal("Store must not run when the existing data set cannot accept uploads")
			return nil, nil
		},
	}
	c := mustWritableDataSetContext(t, client, testDataSetRef(dataSetID, types.NewBigInt(99)),
		WithFWSSDataSetReader(struct{ FWSSDataSetReader }{reader}))
	_, err := c.Upload(context.Background(), bytes.NewReader([]byte("payload")), nil)
	requireDataSetPDPPaymentTerminated(t, err, dataSetID, 3778900)
	if storeCalled {
		t.Fatal("Store was called")
	}
	if reader.calls != 1 || !reader.gotID.Equal(dataSetID) {
		t.Fatalf("reader calls=%d gotID=%s", reader.calls, reader.gotID.String())
	}
}

func mustProviderPullAuthorization(t *testing.T, pieceCID cid.Cid) []byte {
	t.Helper()
	provider := mustWritableProviderContext(t, &fakePDPProviderClient{})
	extraData, err := provider.PresignForCommit(t.Context(), []PieceInput{{PieceCID: pieceCID}})
	if err != nil {
		t.Fatal(err)
	}
	return extraData
}

func checkProviderPullAuthorization(t *testing.T, pieceCID cid.Cid, extraData []byte, withCDN bool, wantErr error) {
	t.Helper()
	original := bytes.Clone(extraData)
	pull := func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
		if wantErr != nil || !bytes.Equal(req.ExtraData, original) {
			t.Fatal("unexpected pull authorization sent to provider")
		}
		req.ExtraData[0] ^= 1
		return completePullResult(req), nil
	}
	client := &fakePDPProviderClient{pullPiecesFn: pull, waitForPullFn: pull}
	provider, err := newProviderContext(testProvider(), client, nil, WithRecordKeeper(testRecordKeeper()), WithCDN(withCDN))
	if err != nil {
		t.Fatal(err)
	}
	req := PullRequest{
		Pieces:    []cid.Cid{pieceCID},
		ExtraData: extraData,
		From: func(cid.Cid) string {
			if wantErr != nil {
				t.Fatal("resolved source before validating authorization")
			}
			return "https://source.example.com/piece"
		},
	}
	for name, call := range map[string]func(context.Context, PullRequest) (*PullResult, error){
		"SubmitPull": provider.SubmitPull,
		"Pull":       provider.Pull,
	} {
		result, err := call(t.Context(), req)
		if !errors.Is(err, wantErr) || (result == nil) != (wantErr != nil) {
			t.Fatalf("%s result=%v error=%v want error=%v", name, result, err, wantErr)
		}
		if !bytes.Equal(extraData, original) {
			t.Fatalf("%s modified caller authorization", name)
		}
	}
}

func TestContextPullRoutesByConcreteType(t *testing.T) {
	info := mustPieceInfo(t)
	dataSetID := types.NewBigInt(42)
	var requests []pdp.PullRequest
	client := &fakePDPProviderClient{
		waitForPullFn: func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
			requests = append(requests, req)
			return completePullResult(req), nil
		},
	}
	request := PullRequest{
		Pieces:    []cid.Cid{info.CIDv2},
		From:      func(cid.Cid) string { return "https://source.example.com/piece" },
		ExtraData: mustProviderPullAuthorization(t, info.CIDv2),
	}
	providerCtx := mustProviderContext(t, client, WithRecordKeeper(testRecordKeeper()))
	if _, err := providerCtx.Pull(context.Background(), request); err != nil {
		t.Fatalf("ProviderContext.Pull: %v", err)
	}
	dataSetCtx := mustDataSetContext(t, client, testDataSetRef(dataSetID, types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
	request.ExtraData = []byte{0x01}
	if _, err := dataSetCtx.Pull(context.Background(), request); err != nil {
		t.Fatalf("DataSetContext.Pull: %v", err)
	}
	if len(requests) != 2 || requests[0].DataSetID != nil || requests[1].DataSetID == nil || !requests[1].DataSetID.Equal(dataSetID) {
		t.Fatalf("pull requests=%+v", requests)
	}
}

func TestContextPullFailWhenQueueFull(t *testing.T) {
	info := mustPieceInfo(t)
	queueFull := fmt.Errorf("pdp.PullPieces: %w: %w", pdp.ErrPullQueueFull,
		&pdp.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Minute})
	tests := []struct {
		name      string
		pullErr   error
		wantWaits int
	}{
		{name: "full queue fails without waiting", pullErr: queueFull},
		{name: "accepted pull is waited for", wantWaits: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			waits := 0
			client := &fakePDPProviderClient{
				waitForPullFn: func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
					if !req.FailOnQueueFull {
						t.Fatal("automatic pull would wait for a full queue")
					}
					if tt.pullErr != nil {
						return nil, tt.pullErr
					}
					waits++
					return completePullResult(req), nil
				},
			}
			c := mustDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
			res, err := c.pull(context.Background(), PullRequest{
				Pieces:    []cid.Cid{info.CIDv2},
				From:      func(cid.Cid) string { return "https://source.example.com/piece" },
				ExtraData: []byte{0x01},
			}, true)
			if waits != tt.wantWaits {
				t.Fatalf("WaitForPullComplete calls=%d want %d", waits, tt.wantWaits)
			}
			if tt.pullErr != nil {
				if !errors.Is(err, pdp.ErrPullQueueFull) {
					t.Fatalf("pull error=%v want pdp.ErrPullQueueFull", err)
				}
				return
			}
			if err != nil || res.Status != PullStatusComplete {
				t.Fatalf("pull result=%+v error=%v want complete", res, err)
			}
		})
	}
}

func TestContextSubmitPullSendsOneRequest(t *testing.T) {
	info := mustPieceInfo(t)
	dataSetID := types.NewBigInt(42)
	const sourceURL = "https://source.example.com/piece"
	var requests []pdp.PullRequest
	client := &fakePDPProviderClient{
		pullPiecesFn: func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
			requests = append(requests, req)
			return &pdp.PullResult{
				Status: pdp.PullStatusPending,
				Pieces: []pdp.PullPieceStatus{{PieceCID: info.CIDv2.String(), Status: pdp.PullStatusPending}},
			}, nil
		},
	}
	providerCtx := mustProviderContext(t, client, WithRecordKeeper(testRecordKeeper()))
	dataSetCtx := mustDataSetContext(t, client, testDataSetRef(dataSetID, types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
	tests := []struct {
		name          string
		submit        func(context.Context, PullRequest) (*PullResult, error)
		extraData     []byte
		wantDataSetID *types.BigInt
	}{
		{name: "ProviderContext", submit: providerCtx.SubmitPull, extraData: mustProviderPullAuthorization(t, info.CIDv2)},
		{name: "DataSetContext", submit: dataSetCtx.SubmitPull, extraData: []byte{0x01, 0x02}, wantDataSetID: &dataSetID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests = nil
			var progress []PullStatus
			res, err := tt.submit(context.Background(), PullRequest{
				Pieces:    []cid.Cid{info.CIDv2},
				From:      func(cid.Cid) string { return sourceURL },
				ExtraData: tt.extraData,
				OnProgress: func(pieceCID cid.Cid, status PullStatus) {
					if !pieceCID.Equals(info.CIDv2) {
						t.Errorf("progress pieceCID=%s, want %s", pieceCID, info.CIDv2)
					}
					progress = append(progress, status)
				},
			})
			if err != nil {
				t.Fatalf("SubmitPull: %v", err)
			}
			if len(requests) != 1 {
				t.Fatalf("PullPieces calls=%d, want 1", len(requests))
			}
			req := requests[0]
			if tt.wantDataSetID == nil && req.DataSetID != nil ||
				tt.wantDataSetID != nil && (req.DataSetID == nil || !req.DataSetID.Equal(*tt.wantDataSetID)) {
				t.Fatalf("DataSetID=%v, want %v", req.DataSetID, tt.wantDataSetID)
			}
			if req.RecordKeeper != testRecordKeeper() || !bytes.Equal(req.ExtraData, tt.extraData) ||
				len(req.Pieces) != 1 || !req.Pieces[0].PieceCID.Equals(info.CIDv2) || req.Pieces[0].SourceURL != sourceURL {
				t.Fatalf("request=%+v", req)
			}
			if res.Status != PullStatusPending || len(res.Pieces) != 1 ||
				!res.Pieces[0].PieceCID.Equals(info.CIDv2) || res.Pieces[0].Status != PullStatusPending {
				t.Fatalf("result=%+v", res)
			}
			if !slices.Equal(progress, []PullStatus{PullStatusPending}) {
				t.Fatalf("progress=%v, want one pending update", progress)
			}
		})
	}
}

func TestContextSubmitPullErrors(t *testing.T) {
	info := mustPieceInfo(t)
	tests := []struct {
		name           string
		extraData      []byte
		providerResult *pdp.PullResult
		providerErr    error
		wantCalls      int
		check          func(error) bool
	}{
		{
			name:  "empty extraData",
			check: func(err error) bool { return errors.Is(err, ErrInvalidArgument) },
		},
		{
			name:      "provider pull queue full",
			extraData: []byte{0x01},
			providerErr: fmt.Errorf("pdp.PullPieces: %w: %w", pdp.ErrPullQueueFull,
				&pdp.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Minute}),
			wantCalls: 1,
			check: func(err error) bool {
				httpErr, ok := errors.AsType[*pdp.HTTPError](err)
				return errors.Is(err, pdp.ErrPullQueueFull) && ok && httpErr.RetryAfter == time.Minute
			},
		},
		{
			name:      "invalid provider piece CID",
			extraData: []byte{0x01},
			providerResult: &pdp.PullResult{
				Status: pdp.PullStatusPending,
				Pieces: []pdp.PullPieceStatus{{PieceCID: "not-a-cid", Status: pdp.PullStatusPending}},
			},
			wantCalls: 1,
			check:     func(err error) bool { return err != nil && strings.Contains(err.Error(), "invalid piece CID") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			client := &fakePDPProviderClient{
				pullPiecesFn: func(context.Context, pdp.PullRequest) (*pdp.PullResult, error) {
					calls++
					return tt.providerResult, tt.providerErr
				},
			}
			c := mustDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
			fromCalls := 0
			_, err := c.SubmitPull(context.Background(), PullRequest{
				Pieces: []cid.Cid{info.CIDv2},
				From: func(cid.Cid) string {
					fromCalls++
					return "https://source.example.com/piece"
				},
				ExtraData: tt.extraData,
			})
			if !tt.check(err) {
				t.Fatalf("SubmitPull error=%v", err)
			}
			if calls != tt.wantCalls || fromCalls != tt.wantCalls {
				t.Fatalf("PullPieces calls=%d From calls=%d, want %d", calls, fromCalls, tt.wantCalls)
			}
		})
	}
}

func TestContextPullLimitBeforeResolvingSources(t *testing.T) {
	info := mustPieceInfo(t)
	req := PullRequest{
		ExtraData: []byte{1},
		From: func(cid.Cid) string {
			t.Fatal("resolved a source for an oversized pull")
			return ""
		},
	}
	for i := range pdp.MaxPullPieces + 1 {
		req.Pieces = append(req.Pieces, testutil.PieceCIDv2WithRawSize(t, info.CIDv1, info.RawSize+uint64(i)))
	}
	c := mustDataSetContext(t, &fakePDPProviderClient{}, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
	for _, pull := range []func(context.Context, PullRequest) (*PullResult, error){c.Pull, c.SubmitPull} {
		if _, err := pull(t.Context(), req); !errors.Is(err, pdp.ErrTooManyPieces) || !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("oversized pull error=%v", err)
		}
	}
}

func TestContextPullRejectsUnrelatedOrMissingPiecesBeforeProgress(t *testing.T) {
	info := mustPieceInfo(t)
	other := testutil.PieceCIDv2WithRawSize(t, info.CIDv1, chain.MinUploadSize)
	for _, status := range []PullStatus{PullStatusComplete, PullStatusFailed} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"status":%q,"pieces":[{"pieceCid":%q,"status":%q}]}`, status, info.CIDv2.String(), status)
		}))
		t.Cleanup(server.Close)
		client, err := pdp.New(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		c := mustDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
		for name, pull := range map[string]func(context.Context, PullRequest) (*PullResult, error){"pull": c.Pull, "submit": c.SubmitPull} {
			t.Run(name+"/"+string(status), func(t *testing.T) {
				req := PullRequest{
					Pieces:     []cid.Cid{other},
					ExtraData:  []byte{1},
					From:       func(cid.Cid) string { return "https://source.example.com/piece" },
					OnProgress: func(cid.Cid, PullStatus) { t.Error("reported invalid progress") },
				}
				got, err := pull(t.Context(), req)
				if got != nil || !errors.Is(err, pdp.ErrInvalidStatus) {
					t.Fatalf("unrelated piece: result=%+v err=%v", got, err)
				}
				req.Pieces = append(req.Pieces, info.CIDv2)
				got, err = pull(t.Context(), req)
				want := []PullPieceResult{{PieceCID: info.CIDv2, Status: status}}
				if !errors.Is(err, pdp.ErrInvalidStatus) || !errors.Is(err, pdp.ErrPullFailed) ||
					got == nil || got.Status != status || !slices.Equal(got.Pieces, want) {
					t.Fatalf("missing piece: result=%+v err=%v", got, err)
				}
			})
		}
	}
}

func TestContextSubmitPullReturnsEveryProviderStatus(t *testing.T) {
	info := mustPieceInfo(t)
	other := testutil.PieceCIDv2WithRawSize(t, info.CIDv1, chain.MinUploadSize)
	client := &fakePDPProviderClient{
		pullPiecesFn: func(context.Context, pdp.PullRequest) (*pdp.PullResult, error) {
			return &pdp.PullResult{
				Status: pdp.PullStatusComplete,
				Pieces: []pdp.PullPieceStatus{
					{PieceCID: info.CIDv2.String(), Status: pdp.PullStatusFailed},
					{PieceCID: other.String(), Status: pdp.PullStatusComplete},
				},
			}, nil
		},
	}
	c := mustDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
	var progress []PullPieceResult
	res, err := c.SubmitPull(context.Background(), PullRequest{
		Pieces:    []cid.Cid{other, info.CIDv2},
		From:      func(cid.Cid) string { return "https://source.example.com/piece" },
		ExtraData: []byte{0x01},
		OnProgress: func(pieceCID cid.Cid, status PullStatus) {
			progress = append(progress, PullPieceResult{PieceCID: pieceCID, Status: status})
		},
	})
	if err != nil {
		t.Fatalf("SubmitPull returned an error for a provider status: %v", err)
	}
	want := []PullPieceResult{
		{PieceCID: info.CIDv2, Status: PullStatusFailed},
		{PieceCID: other, Status: PullStatusComplete},
	}
	if res.Status != PullStatusComplete || !slices.Equal(res.Pieces, want) {
		t.Fatalf("result=%+v, want status complete and pieces %+v", res, want)
	}
	if !slices.Equal(progress, want) {
		t.Fatalf("progress=%+v, want %+v", progress, want)
	}
}

func TestContextPullRequiresEveryPieceComplete(t *testing.T) {
	info := mustPieceInfo(t)
	first := info.CIDv2
	second := testutil.PieceCIDv2WithRawSize(t, info.CIDv1, chain.MinUploadSize)
	status := func(overall pdp.PullStatus, pieces ...pdp.PullPieceStatus) *pdp.PullResult {
		return &pdp.PullResult{Status: overall, Pieces: pieces}
	}
	piece := func(pieceCID cid.Cid, s pdp.PullStatus) pdp.PullPieceStatus {
		return pdp.PullPieceStatus{PieceCID: pieceCID.String(), Status: s}
	}
	finished := func(res *pdp.PullResult, err error) func(context.Context, func(*pdp.PullResult)) (*pdp.PullResult, error) {
		return func(_ context.Context, cb func(*pdp.PullResult)) (*pdp.PullResult, error) {
			cb(res)
			return res, err
		}
	}
	tests := []struct {
		name       string
		wait       func(context.Context, func(*pdp.PullResult)) (*pdp.PullResult, error)
		wantFailed bool
		wantPieces int
	}{
		{
			name:       "every piece complete",
			wait:       finished(status(pdp.PullStatusComplete, piece(first, pdp.PullStatusComplete), piece(second, pdp.PullStatusComplete)), nil),
			wantPieces: 2,
		},
		{
			name:       "complete with a failed piece",
			wait:       finished(status(pdp.PullStatusComplete, piece(first, pdp.PullStatusComplete), piece(second, pdp.PullStatusFailed)), nil),
			wantFailed: true,
			wantPieces: 2,
		},
		{
			name:       "requested piece not in provider pull",
			wait:       finished(status(pdp.PullStatusComplete, piece(first, pdp.PullStatusComplete)), nil),
			wantFailed: true,
			wantPieces: 1,
		},
		{
			name:       "provider reports failure",
			wait:       finished(status(pdp.PullStatusFailed, piece(first, pdp.PullStatusFailed), piece(second, pdp.PullStatusFailed)), pdp.ErrPullFailed),
			wantFailed: true,
			wantPieces: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakePDPProviderClient{
				waitForPullWithCbFn: func(ctx context.Context, _ pdp.PullRequest, cb func(*pdp.PullResult)) (*pdp.PullResult, error) {
					return tt.wait(ctx, cb)
				},
			}
			c := mustDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
			res, err := c.Pull(context.Background(), PullRequest{
				Pieces:    []cid.Cid{first, second},
				From:      func(cid.Cid) string { return "https://source.example.com/piece" },
				ExtraData: []byte{0x01},
			})
			if tt.wantFailed != errors.Is(err, pdp.ErrPullFailed) || !tt.wantFailed && err != nil {
				t.Fatalf("Pull error=%v, want failed=%t", err, tt.wantFailed)
			}
			if res == nil || len(res.Pieces) != tt.wantPieces {
				t.Fatalf("Pull result=%+v, want %d piece statuses", res, tt.wantPieces)
			}
		})
	}

	t.Run("invalid provider piece CID stops polling", func(t *testing.T) {
		client := &fakePDPProviderClient{
			waitForPullWithCbFn: func(ctx context.Context, _ pdp.PullRequest, cb func(*pdp.PullResult)) (*pdp.PullResult, error) {
				cb(status(pdp.PullStatusPending, pdp.PullPieceStatus{PieceCID: "not-a-cid", Status: pdp.PullStatusPending}))
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		c := mustDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)), WithRecordKeeper(testRecordKeeper()))
		_, err := c.Pull(context.Background(), PullRequest{
			Pieces:    []cid.Cid{first},
			From:      func(cid.Cid) string { return "https://source.example.com/piece" },
			ExtraData: []byte{0x01},
		})
		if err == nil || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "invalid piece CID") {
			t.Fatalf("Pull error=%v, want invalid piece CID", err)
		}
	})
}

func TestContextPresignWireShapesRemainStable(t *testing.T) {
	info := mustPieceInfo(t)
	storageSigner := mustTestSigner(t)
	providerCtx, err := newProviderContext(testProvider(), &fakePDPProviderClient{}, storageSigner,
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
		WithCDN(true),
		WithDataSetMetadata(map[string]string{"z": "last", "a": "first"}),
	)
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}
	providerPayload, err := providerCtx.PresignForCommit(context.Background(), []PieceInput{{
		PieceCID:      info.CIDv2,
		PieceMetadata: map[string]string{"z": "last", "a": "first"},
	}})
	if err != nil {
		t.Fatalf("ProviderContext.PresignForCommit: %v", err)
	}
	outer, err := createAndAddArgs.Unpack(providerPayload)
	if err != nil {
		t.Fatalf("unpack create-and-add: %v", err)
	}
	if len(outer) != 2 || len(outer[0].([]byte)) == 0 || len(outer[1].([]byte)) == 0 {
		t.Fatalf("create-and-add payload=%v", outer)
	}
	createValues, err := createDataSetArgs.Unpack(outer[0].([]byte))
	if err != nil {
		t.Fatalf("unpack create payload: %v", err)
	}
	if createValues[0].(common.Address) != testPayer() || strings.Join(createValues[2].([]string), ",") != "a,withCDN,z" {
		t.Fatalf("create values=%v", createValues)
	}
	clientDataSetID := createValues[1].(*big.Int)
	domain := ityped.NewDomain(big.NewInt(314159), testRecordKeeper())
	createMessage := ityped.CreateDataSetMessage(
		clientDataSetID,
		testProvider().Payee,
		decodedMetadataEntries(createValues[2].([]string), createValues[3].([]string)),
	)
	if recovered := recoverRawTypedDataSigner(t, domain, "CreateDataSet", createMessage, createValues[4].([]byte)); recovered != storageSigner.EVMAddress() {
		t.Fatalf("CreateDataSet signer=%s want %s", recovered, storageSigner.EVMAddress())
	}
	providerAddValues, err := addPiecesArgs.Unpack(outer[1].([]byte))
	if err != nil {
		t.Fatalf("unpack provider add payload: %v", err)
	}
	pieceMetadata := [][]ityped.MetadataEntry{
		decodedMetadataEntries(providerAddValues[1].([][]string)[0], providerAddValues[2].([][]string)[0]),
	}
	addMessage, err := ityped.AddPiecesMessage(clientDataSetID, providerAddValues[0].(*big.Int), []cid.Cid{info.CIDv2}, pieceMetadata)
	if err != nil {
		t.Fatalf("build AddPieces message: %v", err)
	}
	if recovered := recoverRawTypedDataSigner(t, domain, "AddPieces", addMessage, providerAddValues[3].([]byte)); recovered != storageSigner.EVMAddress() {
		t.Fatalf("AddPieces signer=%s want %s", recovered, storageSigner.EVMAddress())
	}

	pdpClient, err := pdp.New(testProvider().ServiceURL)
	if err != nil {
		t.Fatalf("pdp.New: %v", err)
	}
	dataSetCtx, err := NewDataSetContext(
		testProvider(),
		pdpClient,
		storageSigner,
		testDataSetRef(types.NewBigInt(42), types.NewBigInt(99)),
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
	)
	if err != nil {
		t.Fatalf("NewDataSetContext: %v", err)
	}
	addPayload, err := dataSetCtx.PresignForCommit(context.Background(), []PieceInput{{
		PieceCID:      info.CIDv2,
		PieceMetadata: map[string]string{"k": "v"},
	}})
	if err != nil {
		t.Fatalf("DataSetContext.PresignForCommit: %v", err)
	}
	addValues, err := addPiecesArgs.Unpack(addPayload)
	if err != nil {
		t.Fatalf("unpack add payload: %v", err)
	}
	if addValues[0].(*big.Int).Sign() == 0 || len(addValues[3].([]byte)) != 65 {
		t.Fatalf("add values=%v", addValues)
	}
	if keys := addValues[1].([][]string); len(keys) != 1 || len(keys[0]) != 1 || keys[0][0] != "k" {
		t.Fatalf("piece metadata keys=%v", keys)
	}

	bytesType, err := abi.NewType("bytes", "", nil)
	if err != nil || bytesArgs[0].Type.String() != bytesType.String() {
		t.Fatalf("bytes ABI type changed: %v", err)
	}
}

func TestContextPresignCompactsEmptyPieceMetadata(t *testing.T) {
	info := mustPieceInfo(t)
	storageSigner := mustTestSigner(t)
	providerCtx, err := newProviderContext(
		testProvider(),
		&fakePDPProviderClient{},
		storageSigner,
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
	)
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}
	dataSetCtx, err := newDataSetContext(
		testProvider(),
		&fakePDPProviderClient{},
		storageSigner,
		testDataSetRef(types.NewBigInt(42), types.NewBigInt(99)),
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
	)
	if err != nil {
		t.Fatalf("NewDataSetContext: %v", err)
	}

	tests := []struct {
		name     string
		presign  func(context.Context, []PieceInput) ([]byte, error)
		combined bool
	}{
		{name: "new data set", presign: providerCtx.PresignForCommit, combined: true},
		{name: "existing data set", presign: dataSetCtx.PresignForCommit},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload, err := test.presign(context.Background(), []PieceInput{{PieceCID: info.CIDv2}})
			if err != nil {
				t.Fatalf("PresignForCommit: %v", err)
			}
			if test.combined {
				outer, err := createAndAddArgs.Unpack(payload)
				if err != nil {
					t.Fatalf("unpack create-and-add: %v", err)
				}
				payload = outer[1].([]byte)
			}
			values, err := addPiecesArgs.Unpack(payload)
			if err != nil {
				t.Fatalf("unpack add pieces: %v", err)
			}
			if keys := values[1].([][]string); len(keys) != 0 {
				t.Fatalf("metadata keys=%v want empty", keys)
			}
			if metadataValues := values[2].([][]string); len(metadataValues) != 0 {
				t.Fatalf("metadata values=%v want empty", metadataValues)
			}
		})
	}
}

func TestContextPresignRetainsMixedPieceMetadataPositions(t *testing.T) {
	first := mustPieceInfo(t)
	second, err := piece.CalculateFromBytes(bytes.Repeat([]byte("mixed-piece"), 128))
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}
	dataSetCtx := mustWritableDataSetContext(
		t,
		&fakePDPProviderClient{},
		testDataSetRef(types.NewBigInt(42), types.NewBigInt(99)),
	)
	payload, err := dataSetCtx.PresignForCommit(context.Background(), []PieceInput{
		{PieceCID: first.CIDv2},
		{PieceCID: second.CIDv2, PieceMetadata: map[string]string{"name": "second"}},
	})
	if err != nil {
		t.Fatalf("PresignForCommit: %v", err)
	}
	values, err := addPiecesArgs.Unpack(payload)
	if err != nil {
		t.Fatalf("unpack add pieces: %v", err)
	}
	wantKeys := [][]string{{}, {"name"}}
	wantValues := [][]string{{}, {"second"}}
	if got := values[1].([][]string); !slices.EqualFunc(got, wantKeys, slices.Equal) {
		t.Fatalf("metadata keys=%v want %v", got, wantKeys)
	}
	if got := values[2].([][]string); !slices.EqualFunc(got, wantValues, slices.Equal) {
		t.Fatalf("metadata values=%v want %v", got, wantValues)
	}
}

func TestContextPresignChecksMessageSizeBeforeSigning(t *testing.T) {
	originalEstimator := estimateAddPiecesMessageSize
	estimateAddPiecesMessageSize = func([]pdp.AddPieceInput, []byte) (int, error) {
		return pdp.MaxAddPiecesMessageSize + 1, nil
	}
	t.Cleanup(func() { estimateAddPiecesMessageSize = originalEstimator })

	newPresigner := []struct {
		name string
		new  func(signer.StorageSigner) func(context.Context, []PieceInput) ([]byte, error)
	}{
		{
			name: "new data set",
			new: func(storageSigner signer.StorageSigner) func(context.Context, []PieceInput) ([]byte, error) {
				ctx, err := newProviderContext(
					testProvider(),
					&fakePDPProviderClient{},
					storageSigner,
					WithPayer(testPayer()),
					WithRecordKeeper(testRecordKeeper()),
					WithChainID(types.ChainID(314159)),
				)
				if err != nil {
					t.Fatalf("NewProviderContext: %v", err)
				}
				return ctx.PresignForCommit
			},
		},
		{
			name: "existing data set",
			new: func(storageSigner signer.StorageSigner) func(context.Context, []PieceInput) ([]byte, error) {
				ctx, err := newDataSetContext(
					testProvider(),
					&fakePDPProviderClient{},
					storageSigner,
					testDataSetRef(types.NewBigInt(42), types.NewBigInt(99)),
					WithPayer(testPayer()),
					WithRecordKeeper(testRecordKeeper()),
					WithChainID(types.ChainID(314159)),
				)
				if err != nil {
					t.Fatalf("NewDataSetContext: %v", err)
				}
				return ctx.PresignForCommit
			},
		},
	}

	for _, test := range newPresigner {
		t.Run(test.name, func(t *testing.T) {
			storageSigner := &trackingStorageSigner{inner: mustTestSigner(t)}
			_, err := test.new(storageSigner)(context.Background(), []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}})
			if !errors.Is(err, ErrInvalidArgument) || !errors.Is(err, pdp.ErrAddPiecesMessageTooLarge) {
				t.Fatalf("error=%v want ErrInvalidArgument and ErrAddPiecesMessageTooLarge", err)
			}
			if storageSigner.calls != 0 {
				t.Fatalf("signer calls=%d want 0", storageSigner.calls)
			}
		})
	}
}

func TestContextPresignRejectsEquivalentDuplicatePieceCIDs(t *testing.T) {
	info := mustPieceInfo(t)
	pieces := []PieceInput{{PieceCID: info.CIDv1}, {PieceCID: info.CIDv2}}
	tests := []struct {
		name    string
		presign func(context.Context, []PieceInput) ([]byte, error)
	}{
		{
			name:    "provider context",
			presign: mustProviderContext(t, &fakePDPProviderClient{}).PresignForCommit,
		},
		{
			name: "data set context",
			presign: mustDataSetContext(
				t,
				&fakePDPProviderClient{},
				testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)),
			).PresignForCommit,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := test.presign(context.Background(), pieces); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "duplicate pieceCID") {
				t.Fatalf("error=%v want duplicate ErrInvalidArgument", err)
			}
		})
	}
}

func TestProviderContextPresignUsesFullWidthClientDataSetID(t *testing.T) {
	oldReader := randReader
	t.Cleanup(func() { randReader = oldReader })
	random := bytes.Repeat([]byte{0xff}, 64)
	randReader = bytes.NewReader(random)

	info := mustPieceInfo(t)
	c := mustWritableProviderContext(t, &fakePDPProviderClient{})
	payload, err := c.PresignForCommit(context.Background(), []PieceInput{{PieceCID: info.CIDv2}})
	if err != nil {
		t.Fatalf("PresignForCommit: %v", err)
	}
	outer, err := createAndAddArgs.Unpack(payload)
	if err != nil {
		t.Fatalf("unpack create-and-add: %v", err)
	}
	createValues, err := createDataSetArgs.Unpack(outer[0].([]byte))
	if err != nil {
		t.Fatalf("unpack create: %v", err)
	}
	clientDataSetID := createValues[1].(*big.Int)
	if clientDataSetID.BitLen() != 256 {
		t.Fatalf("clientDataSetID bit length=%d want 256", clientDataSetID.BitLen())
	}
}

func TestDataSetContextCommitPreservesUint256DataSetID(t *testing.T) {
	info := mustPieceInfo(t)
	large, err := types.BigIntFromBig(new(big.Int).Lsh(big.NewInt(1), 255))
	if err != nil {
		t.Fatalf("BigIntFromBig: %v", err)
	}
	client := &fakePDPProviderClient{
		addPiecesFn: func(_ context.Context, got types.BigInt, _ []pdp.AddPieceInput, _ []byte) (*pdp.AddPiecesResult, error) {
			if !got.Equal(large) {
				t.Fatalf("AddPieces dataSetID=%s want %s", got.String(), large.String())
			}
			return &pdp.AddPiecesResult{TxHash: common.HexToHash("0x11"), StatusURL: "https://sp.example.com/add"}, nil
		},
		waitForAddedFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:            common.HexToHash("0x11"),
				DataSetID:         large,
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(1)},
			}, nil
		},
	}
	c := mustWritableDataSetContext(t, client, testDataSetRef(large, types.NewBigInt(7)))
	result, err := c.Commit(context.Background(), CommitRequest{
		Pieces:    []PieceInput{{PieceCID: info.CIDv2}},
		ExtraData: []byte{0x01},
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if !result.DataSet.DataSetID().Equal(large) {
		t.Fatalf("result dataSetID=%s want %s", result.DataSet.DataSetID().String(), large.String())
	}
}

func TestContextStoreUploadsAndWaits(t *testing.T) {
	data := bytes.Repeat([]byte("store"), 64)
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}
	client := &fakePDPProviderClient{
		uploadStreamingFn: func(_ context.Context, r io.Reader, _ pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("uploaded data=%x err=%v", got, err)
			}
			return &pdp.UploadStreamingResult{PieceCID: info.CIDv2, Size: int64(len(data))}, nil
		},
		waitForPieceFn: func(_ context.Context, got cid.Cid, _ time.Duration) error {
			if got != info.CIDv2 {
				t.Fatalf("WaitForPieceParked CID=%s want %s", got, info.CIDv2)
			}
			return nil
		},
	}
	for _, name := range []string{"provider", "data-set"} {
		t.Run(name, func(t *testing.T) {
			var (
				result *StoreResult
				err    error
			)
			switch name {
			case "provider":
				result, err = mustProviderContext(t, client).Store(context.Background(), bytes.NewReader(data), nil)
			default:
				result, err = mustDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))).Store(context.Background(), bytes.NewReader(data), nil)
			}
			if err != nil {
				t.Fatalf("Store: %v", err)
			}
			if result.PieceCID != info.CIDv2 || result.Size != int64(len(data)) {
				t.Fatalf("Store result=%+v", result)
			}
		})
	}
}

func TestContextStoreRejectsEmptyInputBeforeUpload(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "payload")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteString("consumed"); err != nil {
		t.Fatal(err)
	}
	c := mustProviderContext(t, &fakePDPProviderClient{
		uploadStreamingFn: func(context.Context, io.Reader, pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
			t.Fatal("empty input reached the provider")
			return nil, nil
		},
	})
	for _, r := range []io.Reader{file, bytes.NewReader(nil), &bytes.Buffer{}, strings.NewReader("")} {
		if _, err := c.Store(t.Context(), r, nil); !errors.Is(err, piece.ErrEmptyInput) {
			t.Fatalf("Store(%T) error=%v, want ErrEmptyInput", r, err)
		}
	}
}

func TestContextValidationErrors(t *testing.T) {
	_, err := newProviderContext(Provider{}, &fakePDPProviderClient{}, nil)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero provider error=%v", err)
	}
	providerCtx, err := NewProviderContext(testProvider(), nil, nil)
	if providerCtx != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("NewProviderContext() = (%v, %v), want nil context and ErrInvalidArgument", providerCtx, err)
	}
	dataSetCtx, err := NewDataSetContext(testProvider(), nil, nil, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)))
	if dataSetCtx != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("NewDataSetContext() = (%v, %v), want nil context and ErrInvalidArgument", dataSetCtx, err)
	}
	c := mustProviderContext(t, &fakePDPProviderClient{})
	_, err = c.CreateAndAdd(context.Background(), CreateAndAddRequest{})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("empty commit error=%v", err)
	}
	_, err = c.Pull(context.Background(), PullRequest{})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("empty pull error=%v", err)
	}
	_, err = c.Store(context.Background(), nil, nil)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil store error=%v", err)
	}
}

func TestContextPresignAndPullRejectInvalidInputs(t *testing.T) {
	info := mustPieceInfo(t)
	c := mustWritableProviderContext(t, &fakePDPProviderClient{})

	tooMany := make([]PieceInput, pdp.MaxLegacyAddPiecesBatchSize+1)
	for i := range tooMany {
		tooMany[i] = PieceInput{PieceCID: info.CIDv2}
	}
	legacy, err := c.ForDataSet(testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.PresignForCommit(context.Background(), tooMany)
	if !errors.Is(err, ErrInvalidArgument) || !errors.Is(err, pdp.ErrTooManyPieces) {
		t.Fatalf("too many pieces error=%v", err)
	}

	_, err = c.PresignForCommit(context.Background(), []PieceInput{{
		PieceCID:      info.CIDv2,
		PieceMetadata: map[string]string{strings.Repeat("k", maxMetadataKeyLength+1): "v"},
	}})
	if err == nil || !strings.Contains(err.Error(), "exceeds max length") {
		t.Fatalf("long metadata key error=%v", err)
	}

	_, err = c.PresignForCommit(context.Background(), []PieceInput{{}})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("undefined pieceCID error=%v", err)
	}

	unsigned := mustProviderContext(t, &fakePDPProviderClient{})
	_, err = unsigned.PresignForCommit(context.Background(), []PieceInput{{PieceCID: info.CIDv2}})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("missing payer/chain/recordKeeper error=%v", err)
	}

	_, err = c.Pull(context.Background(), PullRequest{
		Pieces:    []cid.Cid{info.CIDv2},
		From:      func(cid.Cid) string { return "" },
		ExtraData: mustProviderPullAuthorization(t, info.CIDv2),
	})
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "empty source URL") {
		t.Fatalf("empty source URL error=%v", err)
	}
}

func TestContextRejectsPieceCIDsOutsideUploadBounds(t *testing.T) {
	info := mustPieceInfo(t)
	withRawSize := func(rawSize uint64) cid.Cid { return testutil.PieceCIDv2WithRawSize(t, info.CIDv1, rawSize) }
	tests := []struct {
		name     string
		pieceCID cid.Cid
		wantErr  bool
	}{
		{name: "PieceCIDv1", pieceCID: info.CIDv1, wantErr: true},
		{name: "below minimum", pieceCID: withRawSize(chain.MinUploadSize - 1), wantErr: true},
		{name: "minimum", pieceCID: withRawSize(chain.MinUploadSize)},
		{name: "above one GiB padded", pieceCID: withRawSize(1_065_353_217)},
		{name: "two GiB raw", pieceCID: withRawSize(2 << 30)},
		{name: "maximum", pieceCID: withRawSize(chain.MaxUploadSize)},
		{name: "above maximum", pieceCID: withRawSize(chain.MaxUploadSize + 1), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := mustWritableProviderContext(t, &fakePDPProviderClient{})
			pieces := []PieceInput{{PieceCID: tt.pieceCID}}
			_, err := c.PresignForCommit(context.Background(), pieces)
			if tt.wantErr != errors.Is(err, ErrInvalidArgument) || !tt.wantErr && err != nil {
				t.Fatalf("PresignForCommit error=%v, want invalid=%t", err, tt.wantErr)
			}
			if !tt.wantErr {
				return
			}
			_, err = c.CreateAndAdd(context.Background(), CreateAndAddRequest{Pieces: pieces, ExtraData: []byte{0x01}})
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("Commit error=%v, want ErrInvalidArgument", err)
			}
			_, err = c.Pull(context.Background(), PullRequest{
				Pieces:    []cid.Cid{tt.pieceCID},
				From:      func(cid.Cid) string { return "https://source.example.com/piece" },
				ExtraData: mustProviderPullAuthorization(t, info.CIDv2),
			})
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("Pull error=%v, want ErrInvalidArgument", err)
			}
		})
	}
}

func TestNewProviderContextNormalizesTypedNilSigner(t *testing.T) {
	var typedNil *signer.Secp256k1Signer
	c, err := newProviderContext(
		testProvider(),
		&fakePDPProviderClient{},
		typedNil,
		nil,
		WithPayer(testPayer()),
		WithRecordKeeper(testRecordKeeper()),
		WithChainID(types.ChainID(314159)),
	)
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}

	_, err = c.PresignForCommit(context.Background(), []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}})
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "nil signer") {
		t.Fatalf("PresignForCommit error=%v want nil signer ErrInvalidArgument", err)
	}
}

func TestDataSetContextCommitRejectsMismatchedConfirmation(t *testing.T) {
	info := mustPieceInfo(t)
	client := &fakePDPProviderClient{
		addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
			return &pdp.AddPiecesResult{TxHash: common.HexToHash("0x11"), StatusURL: "https://sp.example.com/add"}, nil
		},
		waitForAddedFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:            common.HexToHash("0x11"),
				DataSetID:         types.NewBigInt(99),
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(1)},
			}, nil
		},
	}
	c := mustWritableDataSetContext(t, client, testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)))
	_, err := c.Commit(context.Background(), CommitRequest{
		Pieces:    []PieceInput{{PieceCID: info.CIDv2}},
		ExtraData: []byte{0x01},
	})
	if !errors.Is(err, pdp.ErrInvalidStatus) {
		t.Fatalf("Commit error=%v", err)
	}
}

func TestContextErrorWrappingRetainsCause(t *testing.T) {
	boom := fmt.Errorf("provider unavailable")
	client := &fakePDPProviderClient{
		createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
			return nil, boom
		},
	}
	c := mustWritableProviderContext(t, client)
	_, err := c.CreateAndAdd(context.Background(), CreateAndAddRequest{
		Pieces: []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Commit error=%v want wrapped cause", err)
	}
}

func TestAppendRequiresKnownDefaultTerms(t *testing.T) {
	ref := testDataSetRef(types.NewBigInt(10), types.NewBigInt(42))
	pieces := []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}}
	unknown := matchingRecoveryDataSetInfo(testProvider(), ref.DataSetID(), ref.ClientDataSetID())
	other := *unknown
	other.StorageTermsID = &common.Hash{1}
	for _, tc := range []struct {
		name   string
		reader FWSSDataSetReader
		want   error
	}{
		{"no reader", nil, ErrUninitialized},
		{"unknown terms", &fakeFWSSDataSetReader{info: unknown}, ErrUnsupportedStorageTerms},
		{"other terms", &fakeFWSSDataSetReader{info: &other}, ErrUnsupportedStorageTerms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := mustWritableDataSetContext(t, &fakePDPProviderClient{}, ref, WithFWSSDataSetReader(tc.reader))
			signed, err := target.PresignForCommit(t.Context(), pieces)
			if err != nil {
				t.Fatalf("offline presign: %v", err)
			}
			if _, err := target.SubmitCommit(t.Context(), CommitRequest{Pieces: pieces, ExtraData: signed}); !errors.Is(err, tc.want) {
				t.Fatalf("external commit error = %v, want %v", err, tc.want)
			}
			if _, err := target.Upload(t.Context(), strings.NewReader("payload"), nil); !errors.Is(err, tc.want) {
				t.Fatalf("upload error = %v, want %v", err, tc.want)
			}
			for _, serviceReader := range []FWSSDataSetReader{nil, defaultTermsReader{}} {
				svc := newTestService()
				svc.dsReader = serviceReader
				if _, err := svc.UploadToContexts(t.Context(), strings.NewReader("payload"), []StorageContext{target}, nil); !errors.Is(err, tc.want) {
					t.Fatalf("service reader %T: upload error = %v, want %v", serviceReader, err, tc.want)
				}
			}
		})
	}
}
