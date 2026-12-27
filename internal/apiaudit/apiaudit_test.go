package apiaudit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

const modulePath = "github.com/strahe/synapse-go"

func TestPublicAPIHasNoInternalTypes(t *testing.T) {
	repoRoot := repositoryRoot(t)
	packages := listPackages(t, repoRoot)
	exports := make(map[string]string, len(packages))
	publicPackages := make([]listedPackage, 0, len(packages))
	for _, pkg := range packages {
		if pkg.Export != "" {
			exports[pkg.ImportPath] = pkg.Export
		}
		if isPublicPackage(pkg) {
			publicPackages = append(publicPackages, pkg)
		}
	}
	sort.Slice(publicPackages, func(i, j int) bool {
		return publicPackages[i].ImportPath < publicPackages[j].ImportPath
	})

	fset := token.NewFileSet()
	lookup := func(importPath string) (io.ReadCloser, error) {
		exportFile, ok := exports[importPath]
		if !ok {
			return nil, fmt.Errorf("no export data for %s", importPath)
		}
		return os.Open(exportFile)
	}
	compiledImporter := importer.ForCompiler(fset, "gc", lookup)

	for _, pkg := range publicPackages {
		files := parsePackageFiles(t, fset, pkg)
		info := &types.Info{
			Defs:  make(map[*ast.Ident]types.Object),
			Types: make(map[ast.Expr]types.TypeAndValue),
		}
		config := types.Config{Importer: compiledImporter}
		if _, err := config.Check(pkg.ImportPath, fset, files, info); err != nil {
			t.Fatalf("type-check %s: %v", pkg.ImportPath, err)
		}
		checkExportedDeclarations(t, fset, files, info)
	}
}

func TestInternalTypeDetectionFollowsAliases(t *testing.T) {
	internalPackage := types.NewPackage(modulePath+"/internal/fake", "fake")
	hiddenName := types.NewTypeName(token.NoPos, internalPackage, "Hidden", nil)
	hidden := types.NewNamed(hiddenName, types.NewStruct(nil, nil), nil)

	publicPackage := types.NewPackage(modulePath+"/public", "public")
	aliasName := types.NewTypeName(token.NoPos, publicPackage, "leaked", nil)
	alias := types.NewAlias(aliasName, hidden)

	if got := findInternalType(alias); got != internalPackage.Path() {
		t.Fatalf("findInternalType(alias) = %q, want %q", got, internalPackage.Path())
	}
}

func TestExternalModuleCanConfigureServiceOptions(t *testing.T) {
	repoRoot := repositoryRoot(t)
	dir := t.TempDir()
	goMod := "module apiconfigtest\n\n" +
		"go 1.26.3\n\n" +
		"require " + modulePath + " v0.0.0\n\n" +
		"replace " + modulePath + " => " + filepath.ToSlash(repoRoot) + "\n"
	writeFile(t, filepath.Join(dir, "go.mod"), goMod)

	goSum, err := os.ReadFile(filepath.Join(repoRoot, "go.sum"))
	if err != nil {
		t.Fatalf("read repository go.sum: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), goSum, 0o600); err != nil {
		t.Fatalf("write external go.sum: %v", err)
	}

	writeFile(t, filepath.Join(dir, "options_test.go"), `package apiconfigtest

import (
	"context"
	"iter"
	"errors"
	"fmt"
	"io"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	synapse "github.com/strahe/synapse-go"
	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/filbeam"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/sessionkey"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type paymentRailsReader interface {
	GetRailsAsPayer(context.Context, common.Address, common.Address, types.ListOptions) (*payments.RailPage, error)
	GetRailsAsPayee(context.Context, common.Address, common.Address, types.ListOptions) (*payments.RailPage, error)
	IterateAllRailsAsPayer(context.Context, common.Address, common.Address) iter.Seq2[payments.RailListItem, error]
	IterateAllRailsAsPayee(context.Context, common.Address, common.Address) iter.Seq2[payments.RailListItem, error]
}

func TestConstructorInvalidArguments(t *testing.T) {
	client, err := synapse.New(context.Background())
	if client != nil || !errors.Is(err, synapse.ErrInvalidArgument) {
		t.Fatalf("New = %v, %v; want nil and ErrInvalidArgument", client, err)
	}
	service, err := costs.New(costs.Options{})
	if service != nil || !errors.Is(err, costs.ErrInvalidArgument) {
		t.Fatalf("costs.New = %v, %v; want nil and ErrInvalidArgument", service, err)
	}
}

func TestBroadcastErrorAliases(t *testing.T) {
	want := &types.BroadcastError{Cause: io.ErrUnexpectedEOF}
	err := fmt.Errorf("write: %w", want)
	p, pOK := errors.AsType[*payments.BroadcastError](err)
	s, sOK := errors.AsType[*sessionkey.BroadcastError](err)
	r, rOK := errors.AsType[*spregistry.BroadcastError](err)
	w, wOK := errors.AsType[*warmstorage.BroadcastError](err)
	if !pOK || !sOK || !rOK || !wOK || p != want || s != want || r != want || w != want || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("broadcast aliases did not preserve identity and cause: %v", err)
	}
}

var _ paymentRailsReader = (*payments.Service)(nil)

type nonceManager struct{}

func (nonceManager) Acquire(context.Context) (uint64, func(), error) {
	return 0, func() {}, nil
}

type lifecycle struct{}

func (lifecycle) CheckClosed() error { return nil }

type blockNumberReader struct{}

func (blockNumberReader) BlockNumber(context.Context) (uint64, error) { return 0, nil }

type endorsedProviderSource struct{}

func (endorsedProviderSource) GetEndorsedProviderIDs(context.Context) ([]types.BigInt, error) {
	return []types.BigInt{types.NewBigInt(1)}, nil
}

var (
	sharedNonce      nonceManager
	sharedLifecycle  lifecycle
	sharedBuffer     int64
	sharedTerminator storage.FWSSTerminator

	_ = payments.Options{NonceManager: sharedNonce, Lifecycle: sharedLifecycle, PermitReceiptWait: time.Minute}
	_ = warmstorage.Options{NonceManager: sharedNonce, Lifecycle: sharedLifecycle}
	_ = spregistry.Options{NonceManager: sharedNonce, Lifecycle: sharedLifecycle}
	_ = sessionkey.Options{NonceManager: sharedNonce, Lifecycle: sharedLifecycle}
	_ = storage.PieceStatus{
		DataSetNextChallengeAt:          time.Unix(1, 0),
		DataSetEstimatedProofDeadline:   time.Unix(2, 0),
		InEstimatedChallengeWindow:      true,
		HoursUntilNextChallenge:         1,
		EstimatedProofDeadlinePassed:   false,
	}
	_ costs.ContractCaller = blockNumberReader{}
	_                      = costs.Options{Caller: blockNumberReader{}, Lifecycle: sharedLifecycle}
	pricing = &costs.DataSetPricing{
		StorageTermsID: new(common.Hash),
		PaymentRate:    big.NewInt(0),
		LockupPeriod:   big.NewInt(costs.DefaultLockupPeriod),
	}
	_ = costs.UploadCostOptions{
		BufferEpochs:                   &sharedBuffer,
		Pricing:                        pricing,
		CurrentDataSetLeafCount:        big.NewInt(0),
		CurrentLifecycleReserveBalance: big.NewInt(0),
		PendingOneTimePayments:         big.NewInt(0),
		PDPEndEpoch:                    new(types.Epoch),
	}
	_ = costs.MultiContextRef{
		Pricing:                        pricing,
		CurrentDataSetLeafCount:        big.NewInt(0),
		CurrentLifecycleReserveBalance: big.NewInt(0),
		PendingOneTimePayments:         big.NewInt(0),
		PDPEndEpoch:                    new(types.Epoch),
	}
	_ = costs.LifecycleReserveCalculation{}
	_ = costs.LifecycleReserveFunding{}
	_ func(*costs.Service, context.Context, common.Address, []uint64, *costs.UploadCostOptions) (*costs.UploadCosts, error) = (*costs.Service).GetUploadCosts
	_ func(*costs.Service, context.Context, common.Address, []uint64, []costs.MultiContextRef, *costs.UploadCostOptions) (*costs.MultiContextCosts, error) = (*costs.Service).CalculateMultiContextCosts
	_ func(*warmstorage.PriceList, bool, []uint64) (costs.UploadFees, error) = costs.CalculateUploadFees
	_ func(costs.LifecycleReserveCalculation) (costs.LifecycleReserveFunding, error) = costs.CalculateLifecycleReserveFunding
	_ func(costs.AdditionalLockupCalculation) (costs.AdditionalLockup, error) = costs.CalculateAdditionalLockupRequired
	_ func([]uint64) (*big.Int, error) = costs.PieceSizesToLeafCount
	_ func(*big.Int) (*big.Int, error) = costs.LeafCountToBillableBytes
	_ = filbeam.Options{Lifecycle: sharedLifecycle}
	_ = storage.Options{Lifecycle: sharedLifecycle, DataSetTerminator: sharedTerminator}
	_ = storage.WithFWSSTerminator(sharedTerminator)
	_ = storage.FWSSTerminationOptions{WriteOptions: []warmstorage.WriteOption{warmstorage.WithConfirmations(2)}}
	_ = storage.TerminateServiceOptions{OnSubmitted: func(storage.TerminateServiceSubmission) {}}
	_ = storage.TerminateServiceWaitOptions{Timeout: time.Minute}
	_ = pdp.WithKnownTerminationTxHash(common.Hash{})
	_ func(*storage.Service, context.Context, types.BigInt, *storage.TerminateServiceOptions) (*storage.TerminateServiceSubmission, error) = (*storage.Service).SubmitTerminateService
	_ func(*storage.DataSetContext, context.Context, *storage.TerminateServiceOptions) (*storage.TerminateServiceSubmission, error) = (*storage.DataSetContext).SubmitTerminateService
	_ func(*storage.Service, context.Context, storage.TerminateServiceSubmission, *storage.TerminateServiceWaitOptions) (*storage.TerminateServiceResult, error) = (*storage.Service).WaitForTerminateService
	_ func(*storage.DataSetContext, context.Context, storage.TerminateServiceSubmission, *storage.TerminateServiceWaitOptions) (*storage.TerminateServiceResult, error) = (*storage.DataSetContext).WaitForTerminateService
	_ func(storage.FWSSTerminator, context.Context, types.BigInt, common.Hash, time.Duration, []warmstorage.WriteOption) (*types.WriteResult, types.Epoch, error) = storage.FWSSTerminator.WaitForTermination
	_ func(*payments.Service, context.Context, common.Hash, ...payments.WriteOption) (*types.WriteResult, error) = (*payments.Service).WaitForTransaction
	_ func(*sessionkey.Service, context.Context, common.Hash, ...sessionkey.WriteOption) (*types.WriteResult, error) = (*sessionkey.Service).WaitForTransaction
	_ func(*spregistry.Service, context.Context, common.Hash, ...spregistry.WriteOption) (*types.WriteResult, error) = (*spregistry.Service).WaitForTransaction
	_ func(*warmstorage.Service, context.Context, common.Hash, ...warmstorage.WriteOption) (*types.WriteResult, error) = (*warmstorage.Service).WaitForTransaction
	_ = payments.WithOnSubmitted(func(common.Hash) {})
	_ = sessionkey.WithOnSubmitted(func(common.Hash) {})
	_ = spregistry.WithOnSubmitted(func(common.Hash) {})
	_ storage.EndorsedProviderSource = endorsedProviderSource{}
	_ = storage.ServiceResolverOptions{Endorsements: endorsedProviderSource{}}
	_ = storage.UploadOptions{AllowUnendorsedPrimary: true}
	_ = storage.UploadToContextsOptions{}
	_ = storage.ContextUploadOptions{}
	_ = storage.SelectUploadContextsOptions{AllowUnendorsedPrimary: true}
	_ = storage.SelectUploadContextsOptions{ProviderIDs: []types.BigInt{types.NewBigInt(58), types.NewBigInt(12)}}
	_ = storage.MultiCostOptions{BufferEpochs: &sharedBuffer}
	_ = storage.PrepareOptions{BufferEpochs: &sharedBuffer, PieceSizes: []uint64{128}}
	_ = storage.ContextCostRef{
		Pricing:                        pricing,
		CurrentDataSetLeafCount:        big.NewInt(0),
		CurrentLifecycleReserveBalance: big.NewInt(0),
		PendingOneTimePayments:         big.NewInt(0),
		PDPEndEpoch:                    new(types.Epoch),
	}
	_ = storage.Options{DataSetCostReader: nil}
	_ = storage.Options{UploadBatcher: (*storage.UploadBatcher)(nil)}
	_ = storage.UploadBatcherOptions{Identity: storage.ContextIdentity{}}
	_ = storage.WithUploadIdleWait(time.Second)
	_ = storage.WithoutUploadIdleWait()
	_ = storage.WithUploadMaxWait(time.Minute)
	_ = storage.WithoutUploadMaxWait()
	_ = storage.WithUploadMaxConcurrentSubmissions(2)
	_ = storage.WithUploadBatcher((*storage.UploadBatcher)(nil))
	_ func(storage.DataSetCostReader, context.Context) (uint64, error) = storage.DataSetCostReader.BlockNumber
	_ func(storage.DataSetCostReader, context.Context, types.BigInt, uint64) (*big.Int, error) = storage.DataSetCostReader.GetDataSetLeafCountAt
	_ func(storage.DataSetCostReader, context.Context, types.BigInt, uint64) (*warmstorage.DataSetInfo, error) = storage.DataSetCostReader.GetDataSetAt
	_ func(storage.DataSetCostReader, context.Context, types.BigInt, uint64) (*payments.RailView, error) = storage.DataSetCostReader.GetRailAt
	_ func(storage.UploadBatcherOptions, ...storage.UploadBatcherOption) (*storage.UploadBatcher, error) = storage.NewUploadBatcher
	_ func(*storage.UploadBatcher, context.Context) error = (*storage.UploadBatcher).Flush
	_ func(*storage.UploadBatcher) error                  = (*storage.UploadBatcher).Close
	_ func(*storage.Service, context.Context) error       = (*storage.Service).Flush
	_ func(*storage.Service, context.Context, []uint64, []storage.ContextCostRef, storage.MultiCostOptions, common.Address) (*costs.MultiContextCosts, error) = (*storage.Service).CalculateMultiContextCosts
	_ *storage.DataSetDetails
)
`)

	writeFile(t, filepath.Join(dir, "storage_upload_contract_test.go"), `package apiconfigtest

import (
	"context"
	"io"
	"reflect"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
)

type uploadResolver struct{}

func (uploadResolver) ResolveUploadContexts(context.Context, storage.SelectUploadContextsOptions) ([]storage.StorageContext, error) {
	return nil, nil
}

func (uploadResolver) SelectReplacement(context.Context, storage.SelectProviderContextOptions) (storage.StorageContext, error) {
	return nil, nil
}

type contextResolver struct{}

func (contextResolver) ResolveProviderContext(context.Context, types.BigInt, storage.NewProviderContextOptions) (*storage.ProviderContext, error) {
	return nil, nil
}

func (contextResolver) ResolveDataSetContext(context.Context, types.BigInt, storage.NewDataSetContextOptions) (*storage.DataSetContext, error) {
	return nil, nil
}

type contextSelector struct{}

func (contextSelector) SelectProviderContext(context.Context, storage.SelectProviderContextOptions) (*storage.ProviderContext, error) {
	return nil, nil
}

func (contextSelector) SelectUploadContexts(context.Context, storage.SelectUploadContextsOptions) (*storage.UploadContextSelection, error) {
	return nil, nil
}

type downloadContext struct{}

func (downloadContext) Download(context.Context, cid.Cid) (io.ReadCloser, error) {
	return nil, nil
}

type cdnRetriever struct{}

func (cdnRetriever) DownloadPiece(context.Context, cid.Cid) (io.ReadCloser, error) {
	return nil, nil
}

var (
	_ storage.UploadResolver  = uploadResolver{}
	_ storage.ContextResolver = contextResolver{}
	_ storage.ContextSelector = contextSelector{}
	_ storage.DownloadContext = downloadContext{}
	_ storage.CDNRetriever    = cdnRetriever{}
	_                         = storage.Options{Resolver: uploadResolver{}, ContextResolver: contextResolver{}, ContextSelector: contextSelector{}}
	_                         = storage.DownloadOptions{Context: downloadContext{}}
	_ storage.ContextOption   = storage.WithCDNRetriever(cdnRetriever{})

	_ func(*storage.Service, context.Context, io.Reader, *storage.UploadOptions) (*storage.UploadResult, error) = (*storage.Service).Upload
	_ func(*storage.Service, context.Context, io.Reader, []storage.StorageContext, *storage.UploadToContextsOptions) (*storage.UploadResult, error) = (*storage.Service).UploadToContexts
	_ func(storage.StorageContext) storage.ContextIdentity = storage.StorageContext.ContextIdentity
	_ func(storage.StorageContext) types.BigInt = storage.StorageContext.ProviderID
	_ func(storage.StorageContext) storage.Provider = storage.StorageContext.GetProviderInfo
	_ func(storage.StorageContext) (storage.DataSetRef, bool) = storage.StorageContext.DataSetRef
	_ func(storage.StorageContext) map[string]string = storage.StorageContext.DataSetMetadata
	_ func(storage.StorageContext) string = storage.StorageContext.ServiceURL
	_ func(storage.StorageContext) bool = storage.StorageContext.CDNEnabled
	_ func(storage.StorageContext, cid.Cid) string = storage.StorageContext.PieceURL
	_ func(storage.StorageContext, context.Context, io.Reader, *storage.StoreOptions) (*storage.StoreResult, error) = storage.StorageContext.Store
	_ func(storage.StorageContext, context.Context, cid.Cid) (io.ReadCloser, error) = storage.StorageContext.Download

	_ func(*storage.ProviderContext, context.Context, storage.CreateAndAddRequest) (*storage.CommitResult, error) = (*storage.ProviderContext).CreateAndAdd
	_ func(*storage.ProviderContext, context.Context, storage.CreateAndAddRequest) (*storage.CommitSubmission, error) = (*storage.ProviderContext).SubmitCreateAndAdd
	_ func(*storage.ProviderContext, context.Context, string, types.BigInt) (*storage.CreateDataSetResult, error) = (*storage.ProviderContext).WaitForDataSetCreated
	_ func(*storage.ProviderContext, context.Context, string, types.BigInt, ...storage.CommitStatusOption) (*storage.CommitStatus, error) = (*storage.ProviderContext).GetCreateAndAddStatus
	_ func(*storage.ProviderContext, context.Context, string, types.BigInt, ...storage.CommitStatusOption) (*storage.CommitResult, error) = (*storage.ProviderContext).WaitForCreateAndAdd
	_ func(*storage.DataSetContext, context.Context, storage.CommitRequest) (*storage.CommitResult, error) = (*storage.DataSetContext).Commit
	_ func(*storage.DataSetContext, context.Context, storage.CommitRequest) (*storage.CommitSubmission, error) = (*storage.DataSetContext).SubmitCommit
	_ func(*storage.DataSetContext, context.Context, string, ...storage.CommitStatusOption) (*storage.CommitStatus, error) = (*storage.DataSetContext).GetCommitStatus
	_ func(*storage.DataSetContext, context.Context, string, ...storage.CommitStatusOption) (*storage.CommitResult, error) = (*storage.DataSetContext).WaitForCommit
	_ func(*storage.ProviderContext, context.Context, io.Reader, *storage.ContextUploadOptions) (*storage.UploadResult, error) = (*storage.ProviderContext).Upload
	_ func(*storage.DataSetContext, context.Context, io.Reader, *storage.ContextUploadOptions) (*storage.UploadResult, error) = (*storage.DataSetContext).Upload

	_ storage.StorageContext = (*storage.ProviderContext)(nil)
	_ storage.StorageContext = (*storage.DataSetContext)(nil)
	_ types.BigInt            = storage.CreateDataSetSubmission{}.ClientDataSetID
	_ types.BigInt            = storage.CommitRejectedError{}.ProviderID
	_ storage.CommitStatus    = storage.CommitRejectedError{}.Status
)

func keepStorageContext(ctx storage.StorageContext) storage.StorageContext { return ctx }

func TestStorageContextDoesNotExposeOrchestrationMethods(t *testing.T) {
	contextType := reflect.TypeOf((*storage.StorageContext)(nil)).Elem()
	for _, name := range []string{"PresignForCommit", "Pull", "Commit", "SubmitCommit", "WaitForCommit", "Upload"} {
		if _, ok := contextType.MethodByName(name); ok {
			t.Fatalf("StorageContext unexpectedly exposes %s", name)
		}
	}
}
`)

	writeFile(t, filepath.Join(dir, "storage_signer_test.go"), `package apiconfigtest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"math/big"
	"net/http"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	synapse "github.com/strahe/synapse-go"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
)

type kmsStorageSigner struct {
	key     *ecdsa.PrivateKey
	digests [][]byte
}

type externalEVMSigner struct{}

func (externalEVMSigner) EVMAddress() common.Address { return common.Address{} }

func (externalEVMSigner) Transactor(*big.Int) (*bind.TransactOpts, error) {
	return new(bind.TransactOpts), nil
}

var _ signer.HashSigner = (*kmsStorageSigner)(nil)
var _ signer.StorageSigner = (*kmsStorageSigner)(nil)
var _ signer.EVMSigner = externalEVMSigner{}

func (s *kmsStorageSigner) EVMAddress() common.Address {
	return ethcrypto.PubkeyToAddress(s.key.PublicKey)
}

func (s *kmsStorageSigner) SignHash(hash []byte) ([]byte, error) {
	s.digests = append(s.digests, bytes.Clone(hash))
	return ethcrypto.Sign(hash, s.key)
}

func TestStorageSignerContract(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	kms := &kmsStorageSigner{key: key}
	if _, ok := any(kms).(signer.Signer); ok {
		t.Fatal("KMS signer unexpectedly implements signer.Signer")
	}
	if _, ok := any(kms).(signer.EVMSigner); ok {
		t.Fatal("KMS signer unexpectedly implements signer.EVMSigner")
	}

	_ = synapse.WithStorageSigner(kms)
	identity := storage.ContextIdentity{
		Payer:        common.HexToAddress("0x2001"),
		ChainID:      types.ChainID(314159),
		RecordKeeper: common.HexToAddress("0x2002"),
	}
	batcher, err := storage.NewUploadBatcher(storage.UploadBatcherOptions{
		Identity: identity,
		Signer:   kms,
	}, storage.WithUploadIdleWait(0))
	if err != nil {
		t.Fatalf("NewUploadBatcher: %v", err)
	}
	defer batcher.Close()
	_ = synapse.WithUploadBatching(storage.WithUploadIdleWait(0))
	_ = synapse.WithoutUploadBatching()
	_ = synapse.WithUploadPullConcurrency(1)
	_ = storage.Options{PullConcurrency: 1}
	_ = storage.Options{Signer: kms, UploadBatcher: batcher}
	pdpClient, err := pdp.New("https://pdp.example.com", pdp.WithStreamingHTTPClient(&http.Client{}))
	if err != nil {
		t.Fatalf("pdp.New: %v", err)
	}

	ctx, err := storage.NewProviderContext(
		storage.Provider{
			ID:              types.NewBigInt(1),
			ServiceURL:      "https://pdp.example.com",
			ServiceProvider: common.HexToAddress("0x1001"),
			Payee:           common.HexToAddress("0x1002"),
		},
		pdpClient,
		kms,
		storage.WithPayer(identity.Payer),
		storage.WithChainID(identity.ChainID),
		storage.WithRecordKeeper(identity.RecordKeeper),
		storage.WithUploadBatcher(batcher),
	)
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}
	pieceInfo, err := piece.CalculateFromBytes(bytes.Repeat([]byte{0x42}, 256))
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}
	extraData, err := ctx.PresignForCommit(context.Background(), []storage.PieceInput{{PieceCID: pieceInfo.CIDv2}})
	if err != nil {
		t.Fatalf("PresignForCommit: %v", err)
	}
	if len(extraData) == 0 {
		t.Fatal("PresignForCommit returned empty extra data")
	}
	if len(kms.digests) != 2 {
		t.Fatalf("SignHash calls=%d want 2", len(kms.digests))
	}
	for i, digest := range kms.digests {
		if len(digest) != 32 {
			t.Fatalf("digest %d length=%d want 32", i, len(digest))
		}
	}
}
`)

	writeFile(t, filepath.Join(dir, "data_set_details_test.go"), `package apiconfigtest

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/storage"
)

type partialDataSetFinder struct{}

func (partialDataSetFinder) FindDataSets(context.Context, common.Address, bool) ([]*storage.DataSetDetails, error) {
	return []*storage.DataSetDetails{{IsLive: true, IsManaged: true}}, nil
}

func TestDataSetDetailsPromotedZeroFields(t *testing.T) {
	service, err := storage.New(storage.Options{
		PayerAddress:  common.HexToAddress("0x1001"),
		DataSetFinder: partialDataSetFinder{},
	})
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}

	dataSets, err := service.FindDataSets(context.Background(), nil)
	if err != nil {
		t.Fatalf("FindDataSets: %v", err)
	}
	if len(dataSets) != 1 || dataSets[0] == nil {
		t.Fatalf("FindDataSets returned %#v, want one non-nil record", dataSets)
	}

	details := dataSets[0]
	if !details.DataSetID.IsZero() {
		t.Fatalf("DataSetID=%s want zero", details.DataSetID)
	}
	if !details.ProviderID.IsZero() {
		t.Fatalf("ProviderID=%s want zero", details.ProviderID)
	}
	if details.PDPEndEpoch != 0 {
		t.Fatalf("PDPEndEpoch=%d want zero", details.PDPEndEpoch)
	}
}
`)

	writeFile(t, filepath.Join(dir, "receipt_errors_test.go"), `package apiconfigtest

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/sessionkey"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type receiptBackend struct {
	bind.ContractBackend
	timeout bool
}

func (*receiptBackend) SendTransaction(context.Context, *ethtypes.Transaction) error { return nil }
func (*receiptBackend) BalanceAt(context.Context, common.Address, *big.Int) (*big.Int, error) {
	return new(big.Int), nil
}
func (*receiptBackend) BlockNumber(context.Context) (uint64, error) { return 1, nil }
func (b *receiptBackend) TransactionReceipt(ctx context.Context, _ common.Hash) (*ethtypes.Receipt, error) {
	if b.timeout {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, context.DeadlineExceeded
}

type receiptSigner struct { signer.EVMSigner }

func (s receiptSigner) Transactor(chainID *big.Int) (*bind.TransactOpts, error) {
	opts, err := s.EVMSigner.Transactor(chainID)
	if err != nil { return nil, err }
	opts.GasLimit, opts.GasPrice = 100000, big.NewInt(1)
	return opts, nil
}

func TestReceiptErrorsThroughServices(t *testing.T) {
	for _, aliases := range [][2]error{
		{payments.ErrReceiptTimeout, payments.ErrReceiptRPCFailure},
		{sessionkey.ErrReceiptTimeout, sessionkey.ErrReceiptRPCFailure},
		{spregistry.ErrReceiptTimeout, spregistry.ErrReceiptRPCFailure},
		{warmstorage.ErrReceiptTimeout, warmstorage.ErrReceiptRPCFailure},
	} {
		if aliases[0] != types.ErrReceiptTimeout || aliases[1] != types.ErrReceiptRPCFailure {
			t.Fatal("receipt error aliases must preserve sentinel identity")
		}
	}
	key, err := signer.NewSecp256k1SignerFromBytes([]byte{1})
	if err != nil { t.Fatal(err) }
	sg := receiptSigner{key}
	addr := common.HexToAddress("0x1001")
	for _, timeout := range []bool{false, true} {
		name := "backend deadline"
		want, other := types.ErrReceiptRPCFailure, types.ErrReceiptTimeout
		if timeout {
			name = "wait deadline"
			want, other = other, want
		}
		t.Run(name, func(t *testing.T) {
			backend := &receiptBackend{timeout: timeout}
			p, err := payments.New(payments.Options{Backend: backend, ChainID: 314159, FilPayAddress: addr, Signer: sg, NonceManager: nonceManager{}})
			if err != nil { t.Fatal(err) }
			s, err := sessionkey.New(sessionkey.Options{Backend: backend, ChainID: 314159, RegistryAddress: addr, Signer: sg, NonceManager: nonceManager{}})
			if err != nil { t.Fatal(err) }
			r, err := spregistry.New(spregistry.Options{Client: backend, Backend: backend, ChainID: 314159, Address: addr, Signer: sg, NonceManager: nonceManager{}})
			if err != nil { t.Fatal(err) }
			w, err := warmstorage.New(warmstorage.Options{Client: backend, Backend: backend, ChainID: 314159, FWSS: addr, ViewContract: addr, Signer: sg, NonceManager: nonceManager{}})
			if err != nil { t.Fatal(err) }
			wait := 50 * time.Millisecond
			writes := map[string]func() (*types.WriteResult, error){
				"payments": func() (*types.WriteResult, error) {
					return p.Withdraw(context.Background(), addr, big.NewInt(1), payments.WithSkipPrecheck(), payments.WithWait(wait))
				},
				"sessionkey": func() (*types.WriteResult, error) {
					return s.Revoke(context.Background(), addr, sessionkey.WithWait(wait))
				},
				"spregistry": func() (*types.WriteResult, error) {
					return r.RemoveProvider(context.Background(), spregistry.WithWait(wait))
				},
				"warmstorage": func() (*types.WriteResult, error) {
					return w.TopUpCDNPaymentRails(context.Background(), types.NewBigInt(1), big.NewInt(1), new(big.Int), warmstorage.WithWait(wait))
				},
			}
			for name, write := range writes {
				t.Run(name, func(t *testing.T) {
					result, err := write()
					if !errors.Is(err, want) || errors.Is(err, other) || !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("wait error = %v, want %v with cause and without %v", err, want, other)
					}
					if result == nil || result.Hash == (common.Hash{}) || result.Receipt != nil {
						t.Fatalf("waiting error must retain only submission hash: %+v", result)
					}
				})
			}
		})
	}
}
`)

	cmd := exec.Command("go", "test", "-mod=mod", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("external service Options did not compile: %v\n%s", err, out)
	}
}

func TestRootServiceWiringSharesRuntimeState(t *testing.T) {
	repoRoot := repositoryRoot(t)
	fset := token.NewFileSet()
	filename := filepath.Join(repoRoot, "services.go")
	file, err := parser.ParseFile(fset, filename, nil, 0)
	if err != nil {
		t.Fatalf("parse services.go: %v", err)
	}

	var initServices *ast.BlockStmt
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == "initServices" {
			initServices = fn.Body
			break
		}
	}
	if initServices == nil {
		t.Fatal("initServices not found")
	}

	type expectation struct {
		nonce             bool
		lifecycle         bool
		rootHTTPClientArg string
	}
	expected := map[string]expectation{
		"warmstorage": {nonce: true, lifecycle: true},
		"spregistry":  {nonce: true, lifecycle: true},
		"payments":    {nonce: true, lifecycle: true},
		"sessionkey":  {nonce: true, lifecycle: true},
		"filbeam":     {lifecycle: true, rootHTTPClientArg: "0"},
		"costs":       {lifecycle: true},
		"storage":     {lifecycle: true},
	}
	seen := make(map[string]int, len(expected))

	ast.Inspect(initServices, func(node ast.Node) bool {
		literal, ok := node.(*ast.CompositeLit)
		if !ok {
			return true
		}
		selector, ok := literal.Type.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "Options" {
			return true
		}
		packageName, ok := selector.X.(*ast.Ident)
		if !ok {
			return true
		}
		want, ok := expected[packageName.Name]
		if !ok {
			return true
		}
		seen[packageName.Name]++

		fields := make(map[string]ast.Expr, len(literal.Elts))
		for _, element := range literal.Elts {
			field, ok := element.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			name, ok := field.Key.(*ast.Ident)
			if ok {
				fields[name.Name] = field.Value
			}
		}
		if want.nonce && !isClientSelector(fields["NonceManager"], "nonces") {
			t.Errorf("%s.Options.NonceManager must be c.nonces", packageName.Name)
		}
		if want.lifecycle && !isClientSelector(fields["Lifecycle"], "lifecycle") {
			t.Errorf("%s.Options.Lifecycle must be c.lifecycle", packageName.Name)
		}
		if want.rootHTTPClientArg != "" && !isClientMethodCall(fields["HTTPClient"], "serviceHTTPClient", want.rootHTTPClientArg) {
			t.Errorf("%s.Options.HTTPClient must be c.serviceHTTPClient(%s)", packageName.Name, want.rootHTTPClientArg)
		}
		return true
	})

	for packageName := range expected {
		if seen[packageName] != 1 {
			t.Errorf("%s.Options initializers in initServices = %d, want 1", packageName, seen[packageName])
		}
	}
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func writeFile(t *testing.T, filename, contents string) {
	t.Helper()
	if err := os.WriteFile(filename, []byte(contents), 0o600); err != nil {
		t.Fatalf("write %s: %v", filename, err)
	}
}

type listedPackage struct {
	ImportPath string
	Name       string
	Dir        string
	GoFiles    []string
	CgoFiles   []string
	Export     string
}

func listPackages(t *testing.T, repoRoot string) []listedPackage {
	t.Helper()
	cmd := exec.Command("go", "list", "-json", "-deps", "-export", "./...")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list packages: %v\n%s", err, out)
	}

	decoder := json.NewDecoder(bytes.NewReader(out))
	var packages []listedPackage
	for {
		var pkg listedPackage
		err := decoder.Decode(&pkg)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode package list: %v", err)
		}
		packages = append(packages, pkg)
	}
	return packages
}

func isPublicPackage(pkg listedPackage) bool {
	if pkg.Name == "main" {
		return false
	}
	if pkg.ImportPath != modulePath && !strings.HasPrefix(pkg.ImportPath, modulePath+"/") {
		return false
	}
	if isModuleInternalPath(pkg.ImportPath) {
		return false
	}
	relative := strings.TrimPrefix(pkg.ImportPath, modulePath)
	return relative != "/examples" &&
		!strings.HasPrefix(relative, "/examples/") &&
		relative != "/tests" &&
		!strings.HasPrefix(relative, "/tests/")
}

func parsePackageFiles(t *testing.T, fset *token.FileSet, pkg listedPackage) []*ast.File {
	t.Helper()
	filenames := append(append([]string(nil), pkg.GoFiles...), pkg.CgoFiles...)
	files := make([]*ast.File, 0, len(filenames))
	for _, name := range filenames {
		filename := filepath.Join(pkg.Dir, name)
		file, err := parser.ParseFile(fset, filename, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", filename, err)
		}
		files = append(files, file)
	}
	return files
}

func checkExportedDeclarations(t *testing.T, fset *token.FileSet, files []*ast.File, info *types.Info) {
	t.Helper()
	check := func(label string, pos token.Pos, typ types.Type) {
		if internalPath := findInternalType(typ); internalPath != "" {
			t.Errorf("%s: %s references internal package %s", fset.Position(pos), label, internalPath)
		}
	}
	checkExpr := func(label string, expr ast.Expr) {
		check(label, expr.Pos(), info.TypeOf(expr))
	}

	for _, file := range files {
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if decl.Name.IsExported() {
					check("exported function or method "+decl.Name.Name, decl.Name.Pos(), info.Defs[decl.Name].Type())
				}
			case *ast.GenDecl:
				for _, rawSpec := range decl.Specs {
					switch spec := rawSpec.(type) {
					case *ast.TypeSpec:
						if !spec.Name.IsExported() {
							continue
						}
						if spec.TypeParams != nil {
							for _, field := range spec.TypeParams.List {
								checkExpr("type parameters of "+spec.Name.Name, field.Type)
							}
						}
						structure, ok := spec.Type.(*ast.StructType)
						if !ok {
							checkExpr("exported type "+spec.Name.Name, spec.Type)
							continue
						}
						for _, field := range structure.Fields.List {
							if len(field.Names) == 0 {
								checkExpr("embedded field of "+spec.Name.Name, field.Type)
								continue
							}
							for _, name := range field.Names {
								if name.IsExported() {
									checkExpr("exported field "+spec.Name.Name+"."+name.Name, field.Type)
								}
							}
						}
					case *ast.ValueSpec:
						for _, name := range spec.Names {
							if name.IsExported() {
								check("exported value "+name.Name, name.Pos(), info.Defs[name].Type())
							}
						}
					}
				}
			}
		}
	}
}

func findInternalType(typ types.Type) string {
	seen := make(map[types.Type]bool)
	var visit func(types.Type) string
	visitList := func(list *types.TypeList) string {
		for typ := range list.Types() {
			if internalPath := visit(typ); internalPath != "" {
				return internalPath
			}
		}
		return ""
	}
	visitTuple := func(tuple *types.Tuple) string {
		for variable := range tuple.Variables() {
			if internalPath := visit(variable.Type()); internalPath != "" {
				return internalPath
			}
		}
		return ""
	}
	visitTypeParams := func(list *types.TypeParamList) string {
		for param := range list.TypeParams() {
			if internalPath := visit(param.Constraint()); internalPath != "" {
				return internalPath
			}
		}
		return ""
	}

	visit = func(current types.Type) string {
		if current == nil || seen[current] {
			return ""
		}
		seen[current] = true
		switch current := current.(type) {
		case *types.Alias:
			if isInternalObject(current.Obj()) {
				return current.Obj().Pkg().Path()
			}
			if internalPath := visitList(current.TypeArgs()); internalPath != "" {
				return internalPath
			}
			return visit(current.Rhs())
		case *types.Named:
			if isInternalObject(current.Obj()) {
				return current.Obj().Pkg().Path()
			}
			return visitList(current.TypeArgs())
		case *types.Pointer:
			return visit(current.Elem())
		case *types.Array:
			return visit(current.Elem())
		case *types.Slice:
			return visit(current.Elem())
		case *types.Map:
			if internalPath := visit(current.Key()); internalPath != "" {
				return internalPath
			}
			return visit(current.Elem())
		case *types.Chan:
			return visit(current.Elem())
		case *types.Signature:
			if internalPath := visitTypeParams(current.TypeParams()); internalPath != "" {
				return internalPath
			}
			if internalPath := visitTuple(current.Params()); internalPath != "" {
				return internalPath
			}
			return visitTuple(current.Results())
		case *types.Struct:
			for field := range current.Fields() {
				if field.Exported() || field.Embedded() {
					if internalPath := visit(field.Type()); internalPath != "" {
						return internalPath
					}
				}
			}
		case *types.Interface:
			for method := range current.ExplicitMethods() {
				if internalPath := visit(method.Type()); internalPath != "" {
					return internalPath
				}
			}
			for typ := range current.EmbeddedTypes() {
				if internalPath := visit(typ); internalPath != "" {
					return internalPath
				}
			}
		case *types.TypeParam:
			return visit(current.Constraint())
		case *types.Union:
			for term := range current.Terms() {
				if internalPath := visit(term.Type()); internalPath != "" {
					return internalPath
				}
			}
		}
		return ""
	}
	return visit(typ)
}

func isInternalObject(obj *types.TypeName) bool {
	return obj != nil && obj.Pkg() != nil && isModuleInternalPath(obj.Pkg().Path())
}

func isModuleInternalPath(importPath string) bool {
	relative := strings.TrimPrefix(importPath, modulePath+"/")
	if relative == importPath {
		return false
	}
	return slices.Contains(strings.Split(relative, "/"), "internal")
}

func isClientSelector(expr ast.Expr, field string) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != field {
		return false
	}
	receiver, ok := selector.X.(*ast.Ident)
	return ok && receiver.Name == "c"
}

func isClientMethodCall(expr ast.Expr, method, argument string) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != method {
		return false
	}
	receiver, ok := selector.X.(*ast.Ident)
	if !ok || receiver.Name != "c" {
		return false
	}
	literal, ok := call.Args[0].(*ast.BasicLit)
	return ok && literal.Kind == token.INT && literal.Value == argument
}
