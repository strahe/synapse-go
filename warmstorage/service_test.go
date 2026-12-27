package warmstorage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/strahe/synapse-go/chain"
	iabi "github.com/strahe/synapse-go/internal/abi"
	fwssbind "github.com/strahe/synapse-go/internal/contracts/fwss"
	fwssviewbind "github.com/strahe/synapse-go/internal/contracts/fwssview"
	pdpbind "github.com/strahe/synapse-go/internal/contracts/pdpverifier"
	"github.com/strahe/synapse-go/internal/fwssrecovery"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/types"
)

type warmRevertDataError struct{ data string }

func (e warmRevertDataError) Error() string  { return "execution reverted" }
func (e warmRevertDataError) ErrorCode() int { return 3 }
func (e warmRevertDataError) ErrorData() any { return e.data }

func warmCustomError(name string) error {
	hash := crypto.Keccak256([]byte(name + "()"))
	return warmRevertDataError{data: hexutil.Encode(hash[:4])}
}

// mockCaller implements bind.ContractCaller by routing calls to the
// matching ABI method based on the 4-byte selector, and returning a
// pre-packed reply.
type mockCaller struct {
	fwssABI      abi.ABI
	viewABI      abi.ABI
	pdpABI       abi.ABI
	multicallABI abi.ABI
	// method name → reply bytes or error
	replies               map[string][]byte
	errs                  map[string]error
	lastIn                map[string][]byte
	fwssTargets           map[string]common.Address
	handlers              map[string]func([]byte) ([]byte, error)
	blockNumberFn         func() (uint64, error)
	lastBlock             *big.Int
	rejectNonZeroCallFrom bool
	multicallFn           func([]byte) ([]byte, error)
	multicallSizes        []int
}

func newMockCaller(t *testing.T) *mockCaller {
	t.Helper()
	fABI, err := fwssbind.FWSSMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	vABI, err := fwssviewbind.FWSSViewMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	pABI, err := pdpbind.PDPVerifierMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	mcABI, err := abi.JSON(strings.NewReader(`[{
		"inputs":[{"components":[{"name":"target","type":"address"},{"name":"allowFailure","type":"bool"},{"name":"callData","type":"bytes"}],"name":"calls","type":"tuple[]"}],
		"name":"aggregate3",
		"outputs":[{"components":[{"name":"success","type":"bool"},{"name":"returnData","type":"bytes"}],"name":"returnData","type":"tuple[]"}],
		"stateMutability":"payable",
		"type":"function"
	}]`))
	if err != nil {
		t.Fatal(err)
	}
	return &mockCaller{
		fwssABI:      *fABI,
		viewABI:      *vABI,
		pdpABI:       *pABI,
		multicallABI: mcABI,
		replies:      map[string][]byte{},
		errs:         map[string]error{},
		lastIn:       map[string][]byte{},
		fwssTargets:  map[string]common.Address{},
		handlers:     map[string]func([]byte) ([]byte, error){},
	}
}

func (m *mockCaller) CodeAt(_ context.Context, _ common.Address, _ *big.Int) ([]byte, error) {
	return []byte{0x01}, nil
}

func (m *mockCaller) BlockNumber(context.Context) (uint64, error) {
	if m.blockNumberFn != nil {
		return m.blockNumberFn()
	}
	return 42, nil
}

func (m *mockCaller) CallContract(ctx context.Context, call ethereum.CallMsg, block *big.Int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.rejectNonZeroCallFrom && call.From != (common.Address{}) {
		return nil, errors.New("non-zero eth_call sender")
	}
	data := call.Data
	if len(data) < 4 {
		return nil, errors.New("calldata too short")
	}
	selector := [4]byte{data[0], data[1], data[2], data[3]}
	m.lastBlock = block
	if *call.To == chain.Mainnet.Addresses().Multicall3 && len(data) == 4 {
		want := [4]byte(crypto.Keccak256([]byte("getBlockNumber()")))
		if handler := m.handlers["getBlockNumber"]; handler != nil && selector == want {
			return handler(data)
		}
		return nil, fmt.Errorf("unexpected Multicall3 method %x", selector)
	}
	if [4]byte(m.multicallABI.Methods["aggregate3"].ID) == selector {
		if m.multicallFn != nil {
			return m.multicallFn(data)
		}
		return m.handleMulticall(data)
	}
	return m.handleContractCall(*call.To, data)
}

func (m *mockCaller) handleContractCall(target common.Address, data []byte) ([]byte, error) {
	selector := [4]byte{data[0], data[1], data[2], data[3]}
	// The FWSS ABI also contains the StateView read methods under the same
	// names, so a reply registered for a view method can match here.
	for name, method := range m.fwssABI.Methods {
		if [4]byte(method.ID) == selector {
			m.fwssTargets[name] = target
			m.lastIn[name] = data
			if handler, ok := m.handlers[name]; ok {
				return handler(data)
			}
			if err, ok := m.errs[name]; ok {
				return nil, err
			}
			return m.replies[name], nil
		}
	}
	for name, method := range m.viewABI.Methods {
		if [4]byte(method.ID) == selector {
			m.lastIn[name] = data
			if handler, ok := m.handlers[name]; ok {
				return handler(data)
			}
			if err, ok := m.errs[name]; ok {
				return nil, err
			}
			return m.replies[name], nil
		}
	}
	for name, method := range m.pdpABI.Methods {
		if [4]byte(method.ID) == selector {
			m.lastIn[name] = data
			if handler, ok := m.handlers[name]; ok {
				return handler(data)
			}
			if err, ok := m.errs[name]; ok {
				return nil, err
			}
			return m.replies[name], nil
		}
	}
	return nil, errors.New("no method matches selector")
}

func (m *mockCaller) handleMulticall(data []byte) ([]byte, error) {
	values, err := m.multicallABI.Methods["aggregate3"].Inputs.Unpack(data[4:])
	if err != nil {
		return nil, err
	}
	calls, ok := values[0].([]struct {
		Target       common.Address `json:"target"`
		AllowFailure bool           `json:"allowFailure"`
		CallData     []byte         `json:"callData"`
	})
	if !ok {
		return nil, errors.New("unexpected aggregate3 input type")
	}
	m.multicallSizes = append(m.multicallSizes, len(calls))
	type result3 struct {
		Success    bool
		ReturnData []byte
	}
	results := make([]result3, len(calls))
	for i, call := range calls {
		reply, err := m.handleContractCall(call.Target, call.CallData)
		if err != nil {
			if call.AllowFailure {
				revertData, packErr := packMockRevert(err.Error())
				if packErr != nil {
					return nil, packErr
				}
				results[i] = result3{Success: false, ReturnData: revertData}
				continue
			}
			return nil, err
		}
		results[i] = result3{Success: true, ReturnData: reply}
	}
	return m.multicallABI.Methods["aggregate3"].Outputs.Pack(results)
}

func packMockRevert(reason string) ([]byte, error) {
	stringType, err := abi.NewType("string", "", nil)
	if err != nil {
		return nil, err
	}
	payload, err := (abi.Arguments{{Type: stringType}}).Pack(reason)
	if err != nil {
		return nil, err
	}
	return append([]byte{0x08, 0xc3, 0x79, 0xa0}, payload...), nil
}

func TestToDataSetInfo_ClientDataSetIDAllowsUint256(t *testing.T) {
	large := new(big.Int).Lsh(big.NewInt(1), 200)
	pending := big.NewInt(17)
	reserve := big.NewInt(29)
	got, err := toDataSetInfo(fwssbind.DataSetInfoViewV2{
		DataSetId:               big.NewInt(1),
		PdpRailId:               big.NewInt(2),
		CacheMissRailId:         big.NewInt(3),
		CdnRailId:               big.NewInt(4),
		Payer:                   common.HexToAddress("0x1000000000000000000000000000000000000001"),
		Payee:                   common.HexToAddress("0x2000000000000000000000000000000000000002"),
		ServiceProvider:         common.HexToAddress("0x3000000000000000000000000000000000000003"),
		CommissionBps:           big.NewInt(100),
		ClientDataSetId:         large,
		PdpEndEpoch:             big.NewInt(0),
		ProviderId:              big.NewInt(5),
		PendingOneTimePayments:  pending,
		LifecycleReserveBalance: reserve,
	})
	if err != nil {
		t.Fatalf("toDataSetInfo: %v", err)
	}
	want, err := types.BigIntFromBig(large)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ClientDataSetID.Equal(want) {
		t.Fatalf("ClientDataSetID = %s, want %s", got.ClientDataSetID.String(), large.String())
	}
	if got.PendingOneTimePayments.Cmp(pending) != 0 || got.LifecycleReserveBalance.Cmp(reserve) != 0 {
		t.Fatalf("lifecycle state = (%s, %s), want (%s, %s)", got.PendingOneTimePayments, got.LifecycleReserveBalance, pending, reserve)
	}
	pending.SetInt64(0)
	reserve.SetInt64(0)
	if got.PendingOneTimePayments.Int64() != 17 || got.LifecycleReserveBalance.Int64() != 29 {
		t.Fatal("lifecycle state shares binding input storage")
	}
}

func TestToDataSetInfo_LifecycleStatePreservesNilValues(t *testing.T) {
	got, err := toDataSetInfo(fwssbind.DataSetInfoViewV2{
		DataSetId:       big.NewInt(1),
		PdpRailId:       big.NewInt(2),
		CacheMissRailId: big.NewInt(3),
		CdnRailId:       big.NewInt(4),
		CommissionBps:   new(big.Int),
		ClientDataSetId: new(big.Int),
		PdpEndEpoch:     new(big.Int),
		ProviderId:      big.NewInt(5),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.PendingOneTimePayments != nil || got.LifecycleReserveBalance != nil {
		t.Fatalf(
			"lifecycle state=(%v, %v) want nil values",
			got.PendingOneTimePayments,
			got.LifecycleReserveBalance,
		)
	}
}

func (m *mockCaller) setFWSSReply(t *testing.T, method string, values ...any) {
	t.Helper()
	mth, ok := m.fwssABI.Methods[method]
	if !ok {
		t.Fatalf("fwss method %q not found", method)
	}
	b, err := mth.Outputs.Pack(values...)
	if err != nil {
		t.Fatalf("pack %s: %v", method, err)
	}
	m.replies[method] = b
}

func (m *mockCaller) setViewReply(t *testing.T, method string, values ...any) {
	t.Helper()
	mth, ok := m.viewABI.Methods[method]
	if !ok {
		t.Fatalf("view method %q not found", method)
	}
	b, err := mth.Outputs.Pack(values...)
	if err != nil {
		t.Fatalf("pack %s: %v", method, err)
	}
	m.replies[method] = b
}

func (m *mockCaller) setPDPReply(t *testing.T, method string, values ...any) {
	t.Helper()
	mth, ok := m.pdpABI.Methods[method]
	if !ok {
		t.Fatalf("pdp method %q not found", method)
	}
	b, err := mth.Outputs.Pack(values...)
	if err != nil {
		t.Fatalf("pack %s: %v", method, err)
	}
	m.replies[method] = b
}

func newTestService(t *testing.T) (*Service, *mockCaller) {
	t.Helper()
	mc := newMockCaller(t)
	s, err := New(Options{
		Client:       mc,
		FWSS:         common.HexToAddress("0x1111111111111111111111111111111111111111"),
		ViewContract: common.HexToAddress("0x2222222222222222222222222222222222222222"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, mc
}

func newTestServiceWithPDP(t *testing.T) (*Service, *mockCaller) {
	t.Helper()
	mc := newMockCaller(t)
	return testPDPService(t, mc), mc
}

func testPDPService(t *testing.T, client EthClient) *Service {
	t.Helper()
	s, err := New(Options{
		Client:       client,
		FWSS:         common.HexToAddress("0x1111111111111111111111111111111111111111"),
		ViewContract: common.HexToAddress("0x2222222222222222222222222222222222222222"),
		PDPVerifier:  common.HexToAddress("0x3333333333333333333333333333333333333333"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func dataSetInfoView(id int64) fwssbind.DataSetInfoViewV2 {
	return fwssbind.DataSetInfoViewV2{
		PdpRailId:               big.NewInt(id),
		CacheMissRailId:         big.NewInt(0),
		CdnRailId:               big.NewInt(0),
		Payer:                   common.HexToAddress("0x1000000000000000000000000000000000000001"),
		Payee:                   common.HexToAddress("0x2000000000000000000000000000000000000002"),
		ServiceProvider:         common.HexToAddress("0x3000000000000000000000000000000000000003"),
		CommissionBps:           big.NewInt(0),
		ClientDataSetId:         big.NewInt(id),
		PdpEndEpoch:             big.NewInt(0),
		ProviderId:              big.NewInt(1),
		DataSetId:               big.NewInt(id),
		PendingOneTimePayments:  big.NewInt(0),
		LifecycleReserveBalance: big.NewInt(0),
	}
}

func TestNew_Validation(t *testing.T) {
	mc := newMockCaller(t)
	var typedNilCaller *mockCaller
	for _, tt := range []struct {
		name string
		opts Options
	}{
		{"nil client", Options{FWSS: common.HexToAddress("0x01"), ViewContract: common.HexToAddress("0x02")}},
		{"typed-nil client", Options{Client: typedNilCaller, FWSS: common.HexToAddress("0x01"), ViewContract: common.HexToAddress("0x02")}},
		{"zero FWSS", Options{Client: mc, ViewContract: common.HexToAddress("0x02")}},
		{"zero view contract", Options{Client: mc, FWSS: common.HexToAddress("0x01")}},
		{"negative max multicall calls", Options{Client: mc, FWSS: common.HexToAddress("0x01"), ViewContract: common.HexToAddress("0x02"), MaxMulticallCalls: -1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, err := New(tt.opts)
			if svc != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New() = (%v, %v), want nil service and ErrInvalidArgument", svc, err)
			}
		})
	}
	if svc, err := New(Options{Client: mc, FWSS: common.HexToAddress("0x01"), ViewContract: common.HexToAddress("0x02")}); svc == nil || err != nil {
		t.Fatalf("New(valid) = (%v, %v)", svc, err)
	}
}

func TestNew_TypedNilWriteDependenciesRemainReadOnly(t *testing.T) {
	var nilBackend *mockWriteBackend
	var nilSigner *signer.Secp256k1Signer
	for _, tt := range []struct {
		name    string
		backend Backend
		signer  signer.EVMSigner
	}{
		{"typed-nil backend", nilBackend, newWriteTestSigner(t)},
		{"typed-nil signer", newMockWriteBackend(t), nilSigner},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(Options{
				Client:       newMockCaller(t),
				FWSS:         common.HexToAddress("0x01"),
				ViewContract: common.HexToAddress("0x02"),
				Backend:      tt.backend,
				Signer:       tt.signer,
			})
			if err != nil {
				t.Fatalf("New without write ChainID: %v", err)
			}
			result, err := s.TerminateDataSet(context.Background(), types.NewBigInt(1))
			if result != nil || !errors.Is(err, ErrWriteNotConfigured) {
				t.Fatalf("TerminateDataSet() = (%v, %v), want ErrWriteNotConfigured", result, err)
			}
		})
	}
}

func TestNew_MaxMulticallCalls(t *testing.T) {
	defaultService, _ := newTestService(t)
	if got := defaultService.maxMulticallCalls; got != 64 {
		t.Fatalf("default maxMulticallCalls = %d, want 64", got)
	}

	mc := newMockCaller(t)
	configured, err := New(Options{
		Client:            mc,
		FWSS:              common.HexToAddress("0x01"),
		ViewContract:      common.HexToAddress("0x02"),
		MaxMulticallCalls: 65,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := configured.maxMulticallCalls; got != 65 {
		t.Fatalf("configured maxMulticallCalls = %d, want 65", got)
	}
}

func TestGetPriceList(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "getPriceList", fwssviewbind.PriceList{
		Token: common.HexToAddress("0xabcd"),
		Rates: fwssviewbind.PriceListRates{
			StoragePerTibPerMonth: big.NewInt(1),
			DatasetFeePerMonth:    big.NewInt(2),
			CdnEgressPerTib:       big.NewInt(3),
			CacheMissEgressPerTib: big.NewInt(4),
		},
		Fees: fwssviewbind.PriceListFees{
			CreateDataSetFee:         big.NewInt(5),
			AddPiecesBaseFee:         big.NewInt(6),
			AddPiecesPerPieceFee:     big.NewInt(7),
			SchedulePieceRemovalsFee: big.NewInt(8),
			TerminateFee:             big.NewInt(9),
		},
		Lockups: fwssviewbind.PriceListLockups{
			LifecycleReserveTarget: big.NewInt(10),
			ReplenishThreshold:     big.NewInt(11),
			DefaultLockupPeriod:    big.NewInt(12),
			CdnLockupAmount:        big.NewInt(13),
			CacheMissLockupAmount:  big.NewInt(14),
			CdnLockupPeriod:        big.NewInt(15),
		},
	})

	p, err := s.GetPriceList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p.Token != common.HexToAddress("0xabcd") ||
		p.Rates.StoragePerTiBPerMonth.Int64() != 1 ||
		p.Rates.DatasetFeePerMonth.Int64() != 2 ||
		p.Rates.CDNEgressPerTiB.Int64() != 3 ||
		p.Rates.CacheMissEgressPerTiB.Int64() != 4 ||
		p.Fees.CreateDataSetFee.Int64() != 5 ||
		p.Fees.AddPiecesBaseFee.Int64() != 6 ||
		p.Fees.AddPiecesPerPieceFee.Int64() != 7 ||
		p.Fees.SchedulePieceRemovalsFee.Int64() != 8 ||
		p.Fees.TerminateFee.Int64() != 9 ||
		p.Lockups.LifecycleReserveTarget.Int64() != 10 ||
		p.Lockups.ReplenishThreshold.Int64() != 11 ||
		p.Lockups.DefaultLockupPeriod.Int64() != 12 ||
		p.Lockups.CDNLockupAmount.Int64() != 13 ||
		p.Lockups.CacheMissLockupAmount.Int64() != 14 ||
		p.Lockups.CDNLockupPeriod.Int64() != 15 {
		t.Fatalf("bad price list: %+v", p)
	}
}

func TestGetPriceList_RPCError(t *testing.T) {
	s, mc := newTestService(t)
	mc.errs["getPriceList"] = errors.New("rpc down")
	if _, err := s.GetPriceList(context.Background()); err == nil || !strings.Contains(err.Error(), "rpc down") {
		t.Fatalf("GetPriceList error = %v", err)
	}
}

func TestUnknownStorageTermsAreNotDefault(t *testing.T) {
	var missing *DataSetInfo
	if missing.HasDefaultStorageTerms() || (&DataSetInfo{}).HasDefaultStorageTerms() {
		t.Fatal("missing terms treated as default")
	}
}

func TestGetDataSet_FoundAndMissing(t *testing.T) {
	s, mc := newTestService(t)
	mc.setFWSSReply(t, "getDataSetV2", fwssbind.DataSetInfoViewV2{
		PdpRailId:               big.NewInt(7),
		CacheMissRailId:         big.NewInt(0),
		CdnRailId:               big.NewInt(0),
		Payer:                   common.HexToAddress("0x33"),
		Payee:                   common.HexToAddress("0x44"),
		ServiceProvider:         common.HexToAddress("0x55"),
		CommissionBps:           big.NewInt(100),
		ClientDataSetId:         big.NewInt(1),
		PdpEndEpoch:             big.NewInt(0),
		ProviderId:              big.NewInt(9),
		DataSetId:               big.NewInt(42),
		PendingOneTimePayments:  big.NewInt(17),
		LifecycleReserveBalance: big.NewInt(29),
	})
	got, err := s.GetDataSet(context.Background(), types.NewBigInt(42))
	if err != nil {
		t.Fatal(err)
	}
	if !got.HasDefaultStorageTerms() || !got.DataSetID.Equal(types.NewBigInt(42)) || !got.ProviderID.Equal(types.NewBigInt(9)) ||
		got.PendingOneTimePayments.Cmp(big.NewInt(17)) != 0 || got.LifecycleReserveBalance.Cmp(big.NewInt(29)) != 0 {
		t.Fatalf("got=%+v", got)
	}
	if target := mc.fwssTargets["getDataSetV2"]; target != s.fwssAddr {
		t.Fatalf("getDataSetV2 target=%s want %s", target, s.fwssAddr)
	}

	// not found: pdpRailId=0 → ErrNotFound
	mc.setFWSSReply(t, "getDataSetV2", fwssbind.DataSetInfoViewV2{
		PdpRailId:               big.NewInt(0),
		CacheMissRailId:         big.NewInt(0),
		CdnRailId:               big.NewInt(0),
		CommissionBps:           big.NewInt(0),
		ClientDataSetId:         big.NewInt(0),
		PdpEndEpoch:             big.NewInt(0),
		ProviderId:              big.NewInt(0),
		DataSetId:               big.NewInt(0),
		PendingOneTimePayments:  big.NewInt(0),
		LifecycleReserveBalance: big.NewInt(0),
	})
	got, err = s.GetDataSet(context.Background(), types.NewBigInt(99))
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got err=%v result=%+v", err, got)
	}
	if got != nil {
		t.Errorf("expected nil result with ErrNotFound, got %+v", got)
	}
}

func TestGetDataSet_ZeroDataSetID(t *testing.T) {
	s, mc := newTestService(t)
	mc.setFWSSReply(t, "getDataSetV2", fwssbind.DataSetInfoViewV2{
		PdpRailId:               big.NewInt(0),
		CacheMissRailId:         big.NewInt(0),
		CdnRailId:               big.NewInt(0),
		CommissionBps:           big.NewInt(0),
		ClientDataSetId:         big.NewInt(0),
		PdpEndEpoch:             big.NewInt(0),
		ProviderId:              big.NewInt(0),
		DataSetId:               big.NewInt(0),
		PendingOneTimePayments:  big.NewInt(0),
		LifecycleReserveBalance: big.NewInt(0),
	})
	_, err := s.GetDataSet(context.Background(), types.NewBigInt(0))
	if err == nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for zero data set ID, got %v", err)
	}
}

func TestFindDataSetByClientDataSetIDReturnsMatchingRecord(t *testing.T) {
	s, mc := newTestService(t)
	payer := common.HexToAddress("0x33")
	clientDataSetID := types.NewBigInt(0)
	dataSetID := types.NewBigInt(42)
	view := dataSetInfoView(42)
	view.Payer = payer
	view.ServiceProvider = common.HexToAddress("0x55")
	view.StorageTermsId = common.Hash{0x71}
	view.ClientDataSetId = clientDataSetID.Big()
	view.ProviderId = big.NewInt(9)
	mc.setViewReply(t, "clientNonces", dataSetID.Big())
	mc.setFWSSReply(t, "getDataSetV2", view)

	got, err := s.FindDataSetByClientDataSetID(context.Background(), payer, clientDataSetID)
	if err != nil {
		t.Fatalf("FindDataSetByClientDataSetID: %v", err)
	}
	if got == nil ||
		!got.DataSetID.Equal(dataSetID) ||
		got.Payer != payer ||
		!got.ClientDataSetID.Equal(clientDataSetID) ||
		!got.ProviderID.Equal(types.NewBigInt(9)) ||
		got.ServiceProvider != view.ServiceProvider ||
		got.StorageTermsID == nil || *got.StorageTermsID != view.StorageTermsId {
		t.Fatalf("record=%+v", got)
	}
	if target := mc.fwssTargets["getDataSetV2"]; target != s.fwssAddr {
		t.Fatalf("getDataSetV2 confirmation target=%s want %s", target, s.fwssAddr)
	}
	callData := mc.lastIn["clientNonces"]
	inputs, err := mc.viewABI.Methods["clientNonces"].Inputs.Unpack(callData[4:])
	if err != nil {
		t.Fatalf("unpack clientNonces input: %v", err)
	}
	if inputs[0].(common.Address) != payer || inputs[1].(*big.Int).Sign() != 0 {
		t.Fatalf("clientNonces inputs=%v", inputs)
	}
}

func TestFindDataSetByClientDataSetIDDecodesPackedAddPiecesNonce(t *testing.T) {
	s, mc := newTestService(t)
	payer := common.HexToAddress("0x33")
	clientDataSetID := types.NewBigInt(7)
	dataSetID := types.NewBigInt(42)
	view := dataSetInfoView(42)
	view.Payer = payer
	view.ClientDataSetId = clientDataSetID.Big()
	packed := new(big.Int).Lsh(big.NewInt(5), 128)
	packed.Or(packed, dataSetID.Big())
	mc.setViewReply(t, "clientNonces", packed)
	mc.setFWSSReply(t, "getDataSetV2", view)

	got, err := s.FindDataSetByClientDataSetID(context.Background(), payer, clientDataSetID)
	if err != nil {
		t.Fatalf("FindDataSetByClientDataSetID: %v", err)
	}
	if got == nil || !got.DataSetID.Equal(dataSetID) {
		t.Fatalf("record=%+v want dataSetID %s", got, dataSetID.String())
	}
	inputs, err := mc.fwssABI.Methods["getDataSetV2"].Inputs.Unpack(mc.lastIn["getDataSetV2"][4:])
	if err != nil {
		t.Fatalf("unpack getDataSetV2 input: %v", err)
	}
	if inputs[0].(*big.Int).Cmp(dataSetID.Big()) != 0 {
		t.Fatalf("getDataSetV2 input=%s want %s", inputs[0], dataSetID.String())
	}
}

func TestFindDataSetByClientDataSetIDMappingZeroIsNotFound(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "clientNonces", big.NewInt(0))
	mc.errs["getDataSetV2"] = errors.New("getDataSetV2 must not be called")

	got, err := s.FindDataSetByClientDataSetID(
		context.Background(),
		common.HexToAddress("0x33"),
		types.NewBigInt(7),
	)
	if !errors.Is(err, ErrNotFound) || got != nil {
		t.Fatalf("record=%+v error=%v want ErrNotFound", got, err)
	}
	if errors.Is(err, fwssrecovery.ErrMappingChanged) {
		t.Fatal("unused client ID reported as a changed mapping")
	}
	if _, called := mc.lastIn["getDataSetV2"]; called {
		t.Fatal("zero mapping queried getDataSetV2")
	}
}

func TestFindDataSetByClientDataSetIDRejectsStableCorrelationConflicts(t *testing.T) {
	payer := common.HexToAddress("0x33")
	clientDataSetID := types.NewBigInt(7)
	dataSetID := types.NewBigInt(42)
	tests := []struct {
		name   string
		mutate func(*fwssbind.DataSetInfoViewV2)
	}{
		{
			name: "consumed add nonce or deleted data set",
			mutate: func(view *fwssbind.DataSetInfoViewV2) {
				view.PdpRailId = big.NewInt(0)
			},
		},
		{
			name: "mapped data set ID mismatch",
			mutate: func(view *fwssbind.DataSetInfoViewV2) {
				view.DataSetId = big.NewInt(43)
			},
		},
		{
			name: "payer mismatch",
			mutate: func(view *fwssbind.DataSetInfoViewV2) {
				view.Payer = common.HexToAddress("0x44")
			},
		},
		{
			name: "client data set ID mismatch",
			mutate: func(view *fwssbind.DataSetInfoViewV2) {
				view.ClientDataSetId = big.NewInt(8)
			},
		},
		{
			name: "zero provider ID",
			mutate: func(view *fwssbind.DataSetInfoViewV2) {
				view.ProviderId = big.NewInt(0)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, mc := newTestService(t)
			view := dataSetInfoView(42)
			view.Payer = payer
			view.ClientDataSetId = clientDataSetID.Big()
			test.mutate(&view)
			mc.setFWSSReply(t, "getDataSetV2", view)
			nonceCalls := 0
			mc.handlers["clientNonces"] = func([]byte) ([]byte, error) {
				nonceCalls++
				return mc.viewABI.Methods["clientNonces"].Outputs.Pack(dataSetID.Big())
			}

			got, err := s.FindDataSetByClientDataSetID(context.Background(), payer, clientDataSetID)
			if !errors.Is(err, ErrDataSetCorrelationConflict) || got != nil {
				t.Fatalf("record=%+v error=%v want correlation conflict", got, err)
			}
			consumed, ok := errors.AsType[*fwssrecovery.ConsumedClientDataSetIDError](err)
			if !ok || consumed.Payer != payer || !consumed.ID.Equal(clientDataSetID) {
				t.Fatalf("missing consumption evidence for payer %s and ID %s: %v", payer, clientDataSetID, err)
			}
			if nonceCalls != 2 {
				t.Fatalf("clientNonces calls=%d want 2", nonceCalls)
			}
		})
	}
}

func TestFindDataSetByClientDataSetIDChangedMappingIsNotFound(t *testing.T) {
	for _, next := range []int64{0, 43} {
		t.Run(fmt.Sprintf("42 to %d", next), func(t *testing.T) {
			s, mc := newTestService(t)
			mc.setFWSSReply(t, "getDataSetV2", dataSetInfoView(0))
			nonceCalls := 0
			mc.handlers["clientNonces"] = func([]byte) ([]byte, error) {
				nonceCalls++
				if nonceCalls == 1 {
					return mc.viewABI.Methods["clientNonces"].Outputs.Pack(big.NewInt(42))
				}
				return mc.viewABI.Methods["clientNonces"].Outputs.Pack(big.NewInt(next))
			}

			got, err := s.FindDataSetByClientDataSetID(t.Context(), common.HexToAddress("0x33"), types.NewBigInt(7))
			if !errors.Is(err, ErrNotFound) || !errors.Is(err, fwssrecovery.ErrMappingChanged) || got != nil {
				t.Fatalf("record=%+v error=%v want ErrNotFound with a changed mapping", got, err)
			}
			if _, ok := errors.AsType[*fwssrecovery.ConsumedClientDataSetIDError](err); ok {
				t.Fatal("changed mapping treated as a consumed ID")
			}
			if nonceCalls != 2 {
				t.Fatalf("clientNonces calls=%d want 2", nonceCalls)
			}
		})
	}
}

func TestFindDataSetByClientDataSetIDConfirmsTransientMissingRecord(t *testing.T) {
	s, mc := newTestService(t)
	payer := common.HexToAddress("0x33")
	clientDataSetID := types.NewBigInt(7)
	dataSetID := types.NewBigInt(42)
	view := dataSetInfoView(42)
	view.Payer = payer
	view.ClientDataSetId = clientDataSetID.Big()
	nonceCalls := 0
	mc.handlers["clientNonces"] = func([]byte) ([]byte, error) {
		nonceCalls++
		packed := new(big.Int).Lsh(big.NewInt(int64(4+nonceCalls)), 128)
		packed.Or(packed, dataSetID.Big())
		return mc.viewABI.Methods["clientNonces"].Outputs.Pack(packed)
	}
	// Model replicas at different heights: a standalone record read would
	// miss, while the atomic confirmation sees the mapping and record together.
	inConfirmation := false
	mc.handlers["getDataSetV2"] = func([]byte) ([]byte, error) {
		if !inConfirmation {
			return mc.fwssABI.Methods["getDataSetV2"].Outputs.Pack(dataSetInfoView(0))
		}
		return mc.fwssABI.Methods["getDataSetV2"].Outputs.Pack(view)
	}
	mc.multicallFn = func(data []byte) ([]byte, error) {
		inConfirmation = true
		defer func() { inConfirmation = false }()
		return mc.handleMulticall(data)
	}

	got, err := s.FindDataSetByClientDataSetID(context.Background(), payer, clientDataSetID)
	if err != nil {
		t.Fatalf("FindDataSetByClientDataSetID: %v", err)
	}
	if got == nil || !got.DataSetID.Equal(dataSetID) {
		t.Fatalf("record=%+v want dataSetID %s", got, dataSetID.String())
	}
	if nonceCalls != 2 {
		t.Fatalf("clientNonces calls=%d want initial read plus confirmation", nonceCalls)
	}
	if !slices.Equal(mc.multicallSizes, []int{2}) {
		t.Fatalf("multicall sizes=%v want one atomic two-call confirmation", mc.multicallSizes)
	}
}

func TestFindDataSetByClientDataSetIDPropagatesReadErrors(t *testing.T) {
	payer := common.HexToAddress("0x33")
	clientDataSetID := types.NewBigInt(7)
	dataSetID := types.NewBigInt(42)
	readErr := errors.New("rpc unavailable")
	tests := []struct {
		name  string
		setup func(*testing.T, *mockCaller)
	}{
		{
			name: "initial mapping read",
			setup: func(_ *testing.T, mc *mockCaller) {
				mc.errs["clientNonces"] = readErr
			},
		},
		{
			name: "data set correlation read",
			setup: func(t *testing.T, mc *mockCaller) {
				mc.setViewReply(t, "clientNonces", dataSetID.Big())
				mc.errs["getDataSetV2"] = readErr
			},
		},
		{
			name: "confirmation mapping read",
			setup: func(t *testing.T, mc *mockCaller) {
				mc.setFWSSReply(t, "getDataSetV2", dataSetInfoView(0))
				calls := 0
				mc.handlers["clientNonces"] = func([]byte) ([]byte, error) {
					calls++
					if calls == 1 {
						return mc.viewABI.Methods["clientNonces"].Outputs.Pack(dataSetID.Big())
					}
					return nil, readErr
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, mc := newTestService(t)
			test.setup(t, mc)

			_, err := s.FindDataSetByClientDataSetID(context.Background(), payer, clientDataSetID)
			if !errors.Is(err, readErr) {
				t.Fatalf("error=%v want wrapped read error", err)
			}
		})
	}
}

func TestFindDataSetByClientDataSetIDHonorsCancellation(t *testing.T) {
	s, mc := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := s.FindDataSetByClientDataSetID(ctx, common.HexToAddress("0x33"), types.NewBigInt(7))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v want context.Canceled", err)
	}
	if _, called := mc.lastIn["clientNonces"]; called {
		t.Fatal("canceled lookup reached the contract")
	}
}

func TestFindAddedPiecesByNonce(t *testing.T) {
	payer := common.HexToAddress("0x33")
	nonce := types.NewBigInt(99)
	packed := func(nextPieceID, dataSetID int64) *big.Int {
		v := new(big.Int).Lsh(big.NewInt(nextPieceID), 128)
		return v.Or(v, big.NewInt(dataSetID))
	}
	readErr := errors.New("rpc unavailable")
	tests := []struct {
		name         string
		payer        common.Address
		pieceCount   int
		record       *big.Int
		readErr      error
		wantPieceIDs []uint64
		wantErr      error
		wantNoRead   bool
	}{
		{name: "single piece", payer: payer, pieceCount: 1, record: packed(5, 42), wantPieceIDs: []uint64{4}},
		{name: "several pieces", payer: payer, pieceCount: 3, record: packed(10, 42), wantPieceIDs: []uint64{7, 8, 9}},
		{name: "first pieces of a data set", payer: payer, pieceCount: 2, record: packed(2, 42), wantPieceIDs: []uint64{0, 1}},
		{name: "no record", payer: payer, pieceCount: 1, record: big.NewInt(0), wantErr: ErrNotFound},
		{name: "create-data-set record", payer: payer, pieceCount: 1, record: big.NewInt(42), wantErr: ErrDataSetCorrelationConflict},
		{name: "piece count above recorded next ID", payer: payer, pieceCount: 3, record: packed(2, 42), wantErr: ErrDataSetCorrelationConflict},
		{name: "read error", payer: payer, pieceCount: 1, readErr: readErr, wantErr: readErr},
		{name: "zero payer", pieceCount: 1, wantErr: ErrInvalidArgument, wantNoRead: true},
		{name: "zero piece count", payer: payer, wantErr: ErrInvalidArgument, wantNoRead: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, mc := newTestService(t)
			if tc.record != nil {
				mc.setViewReply(t, "clientNonces", tc.record)
			}
			if tc.readErr != nil {
				mc.errs["clientNonces"] = tc.readErr
			}

			got, err := s.FindAddedPiecesByNonce(context.Background(), tc.payer, nonce, tc.pieceCount)
			callData, read := mc.lastIn["clientNonces"]
			if read == tc.wantNoRead {
				t.Fatalf("contract read=%v, want %v", read, !tc.wantNoRead)
			}
			if tc.wantErr != nil {
				if got != nil || !errors.Is(err, tc.wantErr) {
					t.Fatalf("result=%+v error=%v, want error %v", got, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("FindAddedPiecesByNonce: %v", err)
			}
			if !got.DataSetID.Equal(types.NewBigInt(42)) || len(got.PieceIDs) != len(tc.wantPieceIDs) {
				t.Fatalf("result=%+v, want data set 42 and piece IDs %v", got, tc.wantPieceIDs)
			}
			for i, want := range tc.wantPieceIDs {
				if !got.PieceIDs[i].Equal(types.NewBigInt(want)) {
					t.Fatalf("piece IDs=%v, want %v", got.PieceIDs, tc.wantPieceIDs)
				}
			}
			inputs, err := mc.viewABI.Methods["clientNonces"].Inputs.Unpack(callData[4:])
			if err != nil {
				t.Fatalf("unpack clientNonces input: %v", err)
			}
			if inputs[0].(common.Address) != payer || inputs[1].(*big.Int).Cmp(nonce.Big()) != 0 {
				t.Fatalf("clientNonces inputs=%v", inputs)
			}
		})
	}
}

func TestGetClientDataSets(t *testing.T) {
	s, mc := newTestService(t)
	first, second := dataSetInfoView(1), dataSetInfoView(2)
	second.StorageTermsId = common.Hash{0xab}
	mc.setFWSSReply(t, "getClientDataSetsV2", []fwssbind.DataSetInfoViewV2{first, second})
	list, err := s.GetClientDataSets(context.Background(), common.HexToAddress("0xaa"), types.ListOptions{Offset: 0, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("len=%d", len(list))
	}
	if !list[0].HasDefaultStorageTerms() || list[1].HasDefaultStorageTerms() ||
		list[1].StorageTermsID == nil || *list[1].StorageTermsID != second.StorageTermsId {
		t.Fatalf("storage terms = %v, %v", list[0].StorageTermsID, list[1].StorageTermsID)
	}
	if target := mc.fwssTargets["getClientDataSetsV2"]; target != s.fwssAddr {
		t.Fatalf("getClientDataSetsV2 target=%s want %s", target, s.fwssAddr)
	}
	if _, err := s.GetClientDataSets(context.Background(), common.Address{}, types.ListOptions{Limit: 50}); err == nil || !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument for zero payer, got %v", err)
	}
}

func TestGetDataSetWithMetadataSnapshot(t *testing.T) {
	s, mc := newTestService(t)
	s.maxMulticallCalls = 1
	id := types.NewBigInt(42)
	mc.setFWSSReply(t, "getDataSetV2", dataSetInfoView(42))
	// The record and its read mode disappear together in the next block.
	inSnapshot := false
	mc.multicallFn = func(data []byte) ([]byte, error) {
		inSnapshot = true
		defer func() { inSnapshot = false }()
		return mc.handleMulticall(data)
	}
	mc.handlers["getAllDataSetMetadata"] = func([]byte) ([]byte, error) {
		if !inSnapshot {
			return mc.viewABI.Methods["getAllDataSetMetadata"].Outputs.Pack([]string{}, []string{})
		}
		return mc.viewABI.Methods["getAllDataSetMetadata"].Outputs.Pack([]string{"read"}, []string{"restricted"})
	}
	info, metadata, err := s.GetDataSetWithMetadata(t.Context(), id)
	if err != nil || info == nil || !info.DataSetID.Equal(id) || metadata["read"] != "restricted" {
		t.Fatalf("info=%+v metadata=%v err=%v", info, metadata, err)
	}
	if !slices.Equal(mc.multicallSizes, []int{2}) {
		t.Fatalf("multicall sizes=%v, want one atomic pair", mc.multicallSizes)
	}
	for method, target := range map[string]common.Address{
		"getDataSetV2": s.fwssAddr, "getAllDataSetMetadata": s.viewAddr,
	} {
		data := mc.lastIn[method]
		if mc.fwssTargets[method] != target || len(data) != 36 || new(big.Int).SetBytes(data[4:]).Cmp(id.Big()) != 0 {
			t.Fatalf("%s target=%s data=%x, want target=%s id=%s", method, mc.fwssTargets[method], data, target, id.String())
		}
	}
}

func TestGetDataSetWithMetadataEmptyOrMissing(t *testing.T) {
	s, mc := newTestService(t)
	id := types.NewBigInt(42)
	mc.setViewReply(t, "getAllDataSetMetadata", []string{}, []string{})
	mc.setFWSSReply(t, "getDataSetV2", dataSetInfoView(42))
	info, metadata, err := s.GetDataSetWithMetadata(t.Context(), id)
	if err != nil || info == nil || metadata == nil || len(metadata) != 0 {
		t.Fatalf("present: info=%+v metadata=%v err=%v", info, metadata, err)
	}
	mc.setFWSSReply(t, "getDataSetV2", dataSetInfoView(0))
	info, metadata, err = s.GetDataSetWithMetadata(t.Context(), id)
	if !errors.Is(err, ErrNotFound) || info != nil || metadata != nil {
		t.Fatalf("deleted: info=%+v metadata=%v err=%v", info, metadata, err)
	}
}

func TestGetDataSetWithMetadataRejectsIncompleteSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		conflict bool
		wrongID  bool
		setup    func(*testing.T, *mockCaller)
	}{
		{"wrong data set", true, true, func(t *testing.T, m *mockCaller) {
			m.setFWSSReply(t, "getDataSetV2", dataSetInfoView(43))
		}},
		{"failed metadata read", false, false, func(_ *testing.T, m *mockCaller) {
			m.errs["getAllDataSetMetadata"] = errors.New("unavailable")
		}},
		{"mismatched metadata", true, false, func(t *testing.T, m *mockCaller) {
			m.setViewReply(t, "getAllDataSetMetadata", []string{"read"}, []string{})
		}},
		{"ambiguous metadata", true, false, func(t *testing.T, m *mockCaller) {
			m.setViewReply(t, "getAllDataSetMetadata", []string{"read", "read"}, []string{"restricted", "public"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mc := newTestService(t)
			mc.setFWSSReply(t, "getDataSetV2", dataSetInfoView(42))
			mc.setViewReply(t, "getAllDataSetMetadata", []string{}, []string{})
			tc.setup(t, mc)
			info, metadata, err := s.GetDataSetWithMetadata(t.Context(), types.NewBigInt(42))
			if err == nil || errors.Is(err, ErrNotFound) || info != nil || metadata != nil {
				t.Fatalf("info=%+v metadata=%v err=%v", info, metadata, err)
			}
			if errors.Is(err, iabi.ErrUnexpectedDataSetID) != tc.wrongID {
				t.Fatalf("wrong ID = %t, err=%v", tc.wrongID, err)
			}
			if errors.Is(err, iabi.ErrInconsistentSnapshot) != tc.conflict {
				t.Fatalf("snapshot conflict = %t, err=%v", tc.conflict, err)
			}
		})
	}
}

func TestGetAllDataSetMetadata(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "getAllDataSetMetadata", []string{"source", "withCDN"}, []string{"app", ""})

	got, err := s.GetAllDataSetMetadata(context.Background(), types.NewBigInt(42))
	if err != nil {
		t.Fatal(err)
	}
	if got["source"] != "app" || got["withCDN"] != "" {
		t.Fatalf("metadata=%v", got)
	}
}

func TestGetAllDataSetMetadata_EmptyReturnsEmptyMap(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "getAllDataSetMetadata", []string{}, []string{})
	got, err := s.GetAllDataSetMetadata(context.Background(), types.NewBigInt(42))
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("expected non-nil map, got nil")
	}
	if len(got) != 0 {
		t.Errorf("expected empty map, got %v", got)
	}
}

func TestGetAllDataSetMetadata_ZeroDataSetID(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "getAllDataSetMetadata", []string{}, []string{})
	got, err := s.GetAllDataSetMetadata(context.Background(), types.NewBigInt(0))
	if err == nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for zero data set ID, got map=%v err=%v", got, err)
	}
}

func TestGetApprovedProviderIDs(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "getApprovedProviders", []*big.Int{big.NewInt(1), big.NewInt(2), big.NewInt(3)})
	ids, err := s.GetApprovedProviderIDs(context.Background(), types.ListOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 {
		t.Fatalf("len=%d", len(ids))
	}
}

func TestIsProviderApproved(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "isProviderApproved", true)
	ok, err := s.IsProviderApproved(context.Background(), types.NewBigInt(5))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Error("want true")
	}
}

func TestIsProviderApproved_ZeroProviderID(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "isProviderApproved", false)
	_, err := s.IsProviderApproved(context.Background(), types.NewBigInt(0))
	if err == nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for zero provider ID, got %v", err)
	}
}

func TestGetClientDataSetsLength(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "getClientDataSetsLength", big.NewInt(42))
	n, err := s.GetClientDataSetsLength(context.Background(), common.HexToAddress("0xab"))
	if err != nil {
		t.Fatal(err)
	}
	if n.Int64() != 42 {
		t.Errorf("n=%d", n.Int64())
	}
}

// ---------------------------------------------------------------------------
// Getter tests
// ---------------------------------------------------------------------------

func TestFWSSAddress(t *testing.T) {
	s, _ := newTestService(t)
	want := common.HexToAddress("0x1111111111111111111111111111111111111111")
	if got := s.FWSSAddress(); got != want {
		t.Errorf("FWSSAddress() = %s, want %s", got, want)
	}
}

func TestViewAddress(t *testing.T) {
	s, _ := newTestService(t)
	want := common.HexToAddress("0x2222222222222222222222222222222222222222")
	if got := s.ViewAddress(); got != want {
		t.Errorf("ViewAddress() = %s, want %s", got, want)
	}
}

// ---------------------------------------------------------------------------
// GetApprovedProvidersLength tests
// ---------------------------------------------------------------------------

func TestGetApprovedProvidersLength_Success(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "getApprovedProvidersLength", big.NewInt(17))
	n, err := s.GetApprovedProvidersLength(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n.Int64() != 17 {
		t.Errorf("n=%d, want 17", n.Int64())
	}
}

func TestGetApprovedProvidersLength_Error(t *testing.T) {
	s, mc := newTestService(t)
	mc.errs["getApprovedProvidersLength"] = errors.New("rpc error")
	_, err := s.GetApprovedProvidersLength(context.Background())
	if err == nil {
		t.Error("expected error")
	}
}

// ---------------------------------------------------------------------------
// IsProviderApproved edge cases
// ---------------------------------------------------------------------------

func TestIsProviderApproved_RPCError(t *testing.T) {
	s, mc := newTestService(t)
	mc.errs["isProviderApproved"] = errors.New("rpc error")
	_, err := s.IsProviderApproved(context.Background(), types.NewBigInt(1))
	if err == nil {
		t.Error("expected RPC error")
	}
}

func TestIsProviderApproved_ReturnsFalse(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "isProviderApproved", false)
	ok, err := s.IsProviderApproved(context.Background(), types.NewBigInt(5))
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expected false")
	}
}

// ---------------------------------------------------------------------------
// RPC error paths for low-coverage methods
// ---------------------------------------------------------------------------

func TestGetClientDataSetsLength_RPCError(t *testing.T) {
	s, mc := newTestService(t)
	mc.errs["getClientDataSetsLength"] = errors.New("rpc error")
	_, err := s.GetClientDataSetsLength(context.Background(), common.HexToAddress("0xab"))
	if err == nil {
		t.Error("expected error")
	}
}

func TestGetDataSet_RPCError(t *testing.T) {
	s, mc := newTestService(t)
	mc.errs["getDataSetV2"] = errors.New("rpc error")
	_, err := s.GetDataSet(context.Background(), types.NewBigInt(1))
	if err == nil {
		t.Error("expected error")
	}
}

// ---------------------------------------------------------------------------
// Coverage additions: methods.go / iterate.go / terminate.go
// ---------------------------------------------------------------------------

func TestValidateDataSet_ZeroID(t *testing.T) {
	s, _ := newTestServiceWithPDP(t)
	err := s.ValidateDataSet(context.Background(), types.NewBigInt(0))
	if err == nil || !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument, got %v", err)
	}
}

func TestValidateDataSet_NoPDP(t *testing.T) {
	s, _ := newTestService(t)
	err := s.ValidateDataSet(context.Background(), types.NewBigInt(1))
	if err == nil || !errors.Is(err, ErrPDPVerifierNotConfigured) {
		t.Errorf("expected ErrPDPVerifierNotConfigured, got %v", err)
	}
}

func TestValidateDataSet_NotLive(t *testing.T) {
	dataSetID := types.NewBigInt(1)
	s, mc := newTestServiceWithPDP(t)
	mc.setPDPReply(t, "dataSetLive", false)
	err := s.ValidateDataSet(context.Background(), dataSetID)
	if err == nil {
		t.Fatal("expected error")
	}
	got, ok := errors.AsType[*DataSetNotLiveError](err)
	if !ok {
		t.Fatalf("want DataSetNotLiveError, got %T: %v", err, err)
	}
	if !got.DataSetID.Equal(dataSetID) {
		t.Fatalf("DataSetID=%s want %s", got.DataSetID.String(), dataSetID.String())
	}
	if errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrPDPVerifierNotConfigured) {
		t.Errorf("unexpected sentinel: %v", err)
	}
	if !errors.Is(err, ErrDataSetUnavailable) {
		t.Fatalf("error = %v, want ErrDataSetUnavailable", err)
	}
}

func TestValidateDataSet_MapsUnavailableCustomError(t *testing.T) {
	dataSetID := types.NewBigInt(17)
	s, mc := newTestServiceWithPDP(t)
	mc.errs["dataSetLive"] = warmCustomError("DataSetNotFound")
	err := s.ValidateDataSet(context.Background(), dataSetID)
	if !errors.Is(err, ErrDataSetUnavailable) {
		t.Fatalf("error = %v, want ErrDataSetUnavailable", err)
	}
	got, ok := errors.AsType[*DataSetNotLiveError](err)
	if !ok || !got.DataSetID.Equal(dataSetID) {
		t.Fatalf("error = %v, want DataSetNotLiveError for %s", err, dataSetID)
	}
}

func TestValidateDataSet_WrongListener(t *testing.T) {
	dataSetID := types.NewBigInt(1)
	s, mc := newTestServiceWithPDP(t)
	wantListener := common.HexToAddress("0x000000000000000000000000000000000000dead")
	mc.setPDPReply(t, "dataSetLive", true)
	mc.setPDPReply(t, "getDataSetListener", wantListener)
	err := s.ValidateDataSet(context.Background(), dataSetID)
	if err == nil {
		t.Fatal("expected error")
	}
	got, ok := errors.AsType[*DataSetNotManagedError](err)
	if !ok {
		t.Fatalf("want DataSetNotManagedError, got %T: %v", err, err)
	}
	if !got.DataSetID.Equal(dataSetID) {
		t.Fatalf("DataSetID=%s want %s", got.DataSetID.String(), dataSetID.String())
	}
	if got.Listener != wantListener {
		t.Fatalf("Listener=%s want %s", got.Listener.Hex(), wantListener.Hex())
	}
	if got.ExpectedListener != s.fwssAddr {
		t.Fatalf("ExpectedListener=%s want %s", got.ExpectedListener.Hex(), s.fwssAddr.Hex())
	}
}

func TestValidateDataSet_OK(t *testing.T) {
	s, mc := newTestServiceWithPDP(t)
	mc.setPDPReply(t, "dataSetLive", true)
	mc.setPDPReply(t, "getDataSetListener", common.HexToAddress("0x1111111111111111111111111111111111111111"))
	if err := s.ValidateDataSet(context.Background(), types.NewBigInt(1)); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
}

func TestGetActivePieceCount(t *testing.T) {
	s, mc := newTestServiceWithPDP(t)
	var cursors []string
	mc.handlers["getActivePiecesByCursor"] = func(data []byte) ([]byte, error) {
		method := mc.pdpABI.Methods["getActivePiecesByCursor"]
		args, err := method.Inputs.Unpack(data[4:])
		if err != nil {
			return nil, err
		}
		cursor := args[1].(*big.Int)
		cursors = append(cursors, cursor.String())
		if args[2].(*big.Int).Cmp(big.NewInt(100)) != 0 {
			return nil, fmt.Errorf("limit = %s, want 100", args[2])
		}
		switch cursor.Int64() {
		case 0:
			return method.Outputs.Pack(
				[]pdpbind.CidsCid{{Data: []byte{1}}, {Data: []byte{2}}},
				[]*big.Int{big.NewInt(1), big.NewInt(3)},
				true,
			)
		case 4:
			return method.Outputs.Pack(
				[]pdpbind.CidsCid{{Data: []byte{3}}},
				[]*big.Int{big.NewInt(7)},
				false,
			)
		default:
			return nil, fmt.Errorf("unexpected cursor %s", cursor)
		}
	}
	n, err := s.GetActivePieceCount(context.Background(), types.NewBigInt(1))
	if err != nil {
		t.Fatal(err)
	}
	if n.Int64() != 3 {
		t.Errorf("got %d", n.Int64())
	}
	if !slices.Equal(cursors, []string{"0", "4"}) {
		t.Fatalf("cursors=%v want [0 4]", cursors)
	}
}

func TestGetActivePieceCountPinsHeight(t *testing.T) {
	for _, tc := range []struct {
		name      string
		height    uint64
		multicall bool
	}{
		{"client", 42, false},
		{"multicall", 57, true},
		{"genesis", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mc := newMockCaller(t)
			reads := 0
			var client EthClient = mc
			if tc.multicall {
				client = struct{ EthClient }{mc}
				mc.handlers["getBlockNumber"] = func([]byte) ([]byte, error) {
					reads++
					return new(big.Int).SetUint64(tc.height).FillBytes(make([]byte, 32)), nil
				}
			} else {
				mc.blockNumberFn = func() (uint64, error) {
					reads++
					return tc.height, nil
				}
			}
			s := testPDPService(t, client)
			var heights []string
			mc.handlers["getActivePiecesByCursor"] = func(data []byte) ([]byte, error) {
				heights = append(heights, mc.lastBlock.String())
				method := mc.pdpABI.Methods["getActivePiecesByCursor"]
				args, err := method.Inputs.Unpack(data[4:])
				if err != nil {
					return nil, err
				}
				from := 0
				if len(heights) > 1 && mc.lastBlock == nil {
					from = 50
				}
				start := max(from, int(args[1].(*big.Int).Int64()))
				end := min(start+int(args[2].(*big.Int).Int64()), from+101)
				ids := make([]*big.Int, end-start)
				for i := range ids {
					ids[i] = big.NewInt(int64(start + i))
				}
				return method.Outputs.Pack(make([]pdpbind.CidsCid, len(ids)), ids, end < from+101)
			}
			count, err := s.GetActivePieceCount(t.Context(), types.NewBigInt(1))
			want := fmt.Sprint(tc.height)
			if err != nil || count.Int64() != 101 || reads != 1 || !slices.Equal(heights, []string{want, want}) {
				t.Fatalf("count=%v, err=%v, height reads=%d, pages=%v", count, err, reads, heights)
			}
		})
	}
}

func TestGetActivePieceCountReadFailures(t *testing.T) {
	rpcErr := errors.New("read failed")
	t.Run("height", func(t *testing.T) {
		s, mc := newTestServiceWithPDP(t)
		mc.blockNumberFn = func() (uint64, error) { return 0, rpcErr }
		mc.handlers["getBlockNumber"] = func([]byte) ([]byte, error) {
			t.Fatal("unexpected fallback after BlockNumber error")
			return nil, nil
		}
		n, err := s.GetActivePieceCount(t.Context(), types.NewBigInt(1))
		if n != nil || !errors.Is(err, rpcErr) || mc.lastIn["getActivePiecesByCursor"] != nil {
			t.Fatalf("count=%v, err=%v, calls=%v", n, err, mc.lastIn)
		}
	})
	t.Run("multicall height", func(t *testing.T) {
		mc := newMockCaller(t)
		s := testPDPService(t, struct{ EthClient }{mc})
		mc.handlers["getBlockNumber"] = func([]byte) ([]byte, error) { return nil, rpcErr }
		if n, err := s.GetActivePieceCount(t.Context(), types.NewBigInt(1)); n != nil || !errors.Is(err, rpcErr) {
			t.Fatalf("count=%v, err=%v", n, err)
		}
		overflow := make([]byte, 32)
		overflow[23] = 1
		for _, data := range [][]byte{nil, {1}, make([]byte, 33), overflow} {
			mc.handlers["getBlockNumber"] = func([]byte) ([]byte, error) { return data, nil }
			n, err := s.GetActivePieceCount(t.Context(), types.NewBigInt(1))
			if n != nil || err == nil || mc.lastIn["getActivePiecesByCursor"] != nil {
				t.Fatalf("height %x: count=%v, err=%v, calls=%v", data, n, err, mc.lastIn)
			}
		}
	})
	t.Run("second page", func(t *testing.T) {
		s, mc := newTestServiceWithPDP(t)
		const method = "getActivePiecesByCursor"
		mc.handlers[method] = func([]byte) ([]byte, error) {
			delete(mc.handlers, method)
			mc.errs[method] = rpcErr
			return mc.pdpABI.Methods[method].Outputs.Pack([]pdpbind.CidsCid{{}}, []*big.Int{big.NewInt(1)}, true)
		}
		n, err := s.GetActivePieceCount(t.Context(), types.NewBigInt(1))
		if n != nil || !errors.Is(err, rpcErr) {
			t.Fatalf("count=%v, err=%v", n, err)
		}
	})
}

func TestGetActivePieceCount_RejectsMalformedPages(t *testing.T) {
	maxUint256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	tests := []struct {
		name     string
		pieces   []pdpbind.CidsCid
		pieceIDs []*big.Int
		hasMore  bool
		want     string
	}{
		{name: "mismatched arrays", pieces: []pdpbind.CidsCid{{}}, want: "mismatched pieces"},
		{name: "empty continuation", hasMore: true, want: "empty page reported more"},
		{name: "non-increasing IDs", pieces: []pdpbind.CidsCid{{}, {}}, pieceIDs: []*big.Int{big.NewInt(2), big.NewInt(2)}, want: "non-increasing piece ID"},
		{name: "cursor overflow", pieces: []pdpbind.CidsCid{{}}, pieceIDs: []*big.Int{maxUint256}, hasMore: true, want: "cursor cannot advance"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, mc := newTestServiceWithPDP(t)
			mc.setPDPReply(t, "getActivePiecesByCursor", tt.pieces, tt.pieceIDs, tt.hasMore)
			_, err := s.GetActivePieceCount(context.Background(), types.NewBigInt(1))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err=%v want %q", err, tt.want)
			}
		})
	}
}

func TestGetActivePieceCount_ZeroID(t *testing.T) {
	s, _ := newTestServiceWithPDP(t)
	_, err := s.GetActivePieceCount(context.Background(), types.NewBigInt(0))
	if err == nil || !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument, got %v", err)
	}
}

func TestGetActivePieceCount_NoPDP(t *testing.T) {
	s, _ := newTestService(t)
	_, err := s.GetActivePieceCount(context.Background(), types.NewBigInt(1))
	if err == nil || !errors.Is(err, ErrPDPVerifierNotConfigured) {
		t.Errorf("expected ErrPDPVerifierNotConfigured, got %v", err)
	}
}

func TestGetActivePieceCount_UnavailableDataSet(t *testing.T) {
	s, mc := newTestServiceWithPDP(t)
	want := warmCustomError("DataSetNotLive")
	mc.errs["getActivePiecesByCursor"] = want
	_, err := s.GetActivePieceCount(context.Background(), types.NewBigInt(1))
	if !errors.Is(err, ErrDataSetUnavailable) || !errors.Is(err, want) {
		t.Fatalf("error = %v, want unavailable sentinel and original error", err)
	}
}

func TestHasActivePieces(t *testing.T) {
	tests := []struct {
		name      string
		leafCount *big.Int
		want      bool
	}{
		{name: "has piece", leafCount: big.NewInt(1), want: true},
		{name: "empty", leafCount: new(big.Int), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, mc := newTestServiceWithPDP(t)
			mc.setPDPReply(t, "getDataSetLeafCount", tt.leafCount)

			got, err := s.HasActivePieces(context.Background(), types.NewBigInt(42))
			if err != nil {
				t.Fatalf("HasActivePieces: %v", err)
			}
			if got != tt.want {
				t.Fatalf("HasActivePieces() = %t, want %t", got, tt.want)
			}

			method := mc.pdpABI.Methods["getDataSetLeafCount"]
			args, err := method.Inputs.Unpack(mc.lastIn["getDataSetLeafCount"][4:])
			if err != nil {
				t.Fatalf("unpack getDataSetLeafCount input: %v", err)
			}
			if len(args) != 1 || args[0].(*big.Int).Cmp(big.NewInt(42)) != 0 {
				t.Fatalf("getDataSetLeafCount args = %v, want [42]", args)
			}
		})
	}
}

func TestHasActivePieces_UnavailableDataSet(t *testing.T) {
	tests := []error{
		errors.New("execution reverted: Data set not live"),
		errors.New("execution reverted: DataSetNotFound()"),
	}
	for _, wantErr := range tests {
		t.Run(wantErr.Error(), func(t *testing.T) {
			s, mc := newTestServiceWithPDP(t)
			mc.errs["getDataSetLeafCount"] = wantErr

			got, err := s.HasActivePieces(context.Background(), types.NewBigInt(1))
			if err != nil {
				t.Fatalf("HasActivePieces: %v", err)
			}
			if got {
				t.Fatal("HasActivePieces() = true, want false")
			}
		})
	}
}

func TestHasActivePieces_PropagatesError(t *testing.T) {
	s, mc := newTestServiceWithPDP(t)
	want := errors.New("rpc unavailable")
	mc.errs["getDataSetLeafCount"] = want

	_, err := s.HasActivePieces(context.Background(), types.NewBigInt(1))
	if !errors.Is(err, want) {
		t.Fatalf("HasActivePieces error = %v, want wrapped %v", err, want)
	}
}

func TestHasActivePieces_ZeroID(t *testing.T) {
	s, _ := newTestServiceWithPDP(t)
	_, err := s.HasActivePieces(context.Background(), types.BigInt{})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("HasActivePieces error = %v, want ErrInvalidArgument", err)
	}
}

func TestHasActivePieces_NoPDP(t *testing.T) {
	s, _ := newTestService(t)
	_, err := s.HasActivePieces(context.Background(), types.NewBigInt(1))
	if !errors.Is(err, ErrPDPVerifierNotConfigured) {
		t.Fatalf("HasActivePieces error = %v, want ErrPDPVerifierNotConfigured", err)
	}
}

func TestGetOwner(t *testing.T) {
	s, mc := newTestService(t)
	want := common.HexToAddress("0xabcdefabcdefabcdefabcdefabcdefabcdefabcd")
	mc.setFWSSReply(t, "owner", want)
	got, err := s.GetOwner(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("got %s", got.Hex())
	}
}

func TestIsOwner(t *testing.T) {
	s, mc := newTestService(t)
	want := common.HexToAddress("0xabcdefabcdefabcdefabcdefabcdefabcdefabcd")
	mc.setFWSSReply(t, "owner", want)
	ok, err := s.IsOwner(context.Background(), want)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Error("expected true")
	}
	mc.setFWSSReply(t, "owner", want)
	ok, err = s.IsOwner(context.Background(), common.HexToAddress("0xdead"))
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expected false")
	}
}

func TestGetOwner_RPCError(t *testing.T) {
	s, mc := newTestService(t)
	mc.errs["owner"] = errors.New("rpc error")
	_, err := s.GetOwner(context.Background())
	if err == nil {
		t.Error("expected error")
	}
}

func TestGetPDPConfig(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "getPDPConfig",
		uint64(7200),
		big.NewInt(60),
		big.NewInt(5),
		big.NewInt(100),
	)
	cfg, err := s.GetPDPConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxProvingPeriod != 7200 || cfg.ChallengeWindowSize.Int64() != 60 || cfg.ChallengesPerProof.Int64() != 5 || cfg.InitChallengeWindowStart.Int64() != 100 {
		t.Errorf("got %+v", cfg)
	}
}

func TestGetPDPConfig_RPCError(t *testing.T) {
	s, mc := newTestService(t)
	mc.errs["getPDPConfig"] = errors.New("rpc error")
	_, err := s.GetPDPConfig(context.Background())
	if err == nil {
		t.Error("expected error")
	}
}

func TestGetClientDataSetIds(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "clientDataSets", []*big.Int{big.NewInt(1), big.NewInt(2), big.NewInt(3)})
	ids, err := s.GetClientDataSetIds(context.Background(), common.HexToAddress("0xabcd"), types.ListOptions{Offset: 0, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 || !ids[0].Equal(types.NewBigInt(1)) || !ids[2].Equal(types.NewBigInt(3)) {
		t.Errorf("got %+v", ids)
	}
}

func TestGetClientDataSetIds_ZeroPayer(t *testing.T) {
	s, _ := newTestService(t)
	_, err := s.GetClientDataSetIds(context.Background(), common.Address{}, types.ListOptions{Limit: 10})
	if err == nil || !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("expected ErrInvalidArgument, got %v", err)
	}
}

func TestTerminateDataSet_WriteNotConfigured(t *testing.T) {
	s, _ := newTestService(t)
	_, err := s.TerminateDataSet(context.Background(), types.NewBigInt(1))
	if err == nil || !errors.Is(err, ErrWriteNotConfigured) {
		t.Errorf("expected ErrWriteNotConfigured, got %v", err)
	}
}

func TestIterateAllApprovedProviderIDs_Success(t *testing.T) {
	s, mc := newTestService(t)
	// Single page under defaultIteratePageSize terminates after one call.
	mc.setViewReply(t, "getApprovedProviders", []*big.Int{big.NewInt(1), big.NewInt(2)})
	var got []types.BigInt
	for id, err := range s.IterateAllApprovedProviderIDs(context.Background()) {
		if err != nil {
			t.Fatalf("iter err: %v", err)
		}
		got = append(got, id)
	}
	if len(got) != 2 || !got[0].Equal(types.NewBigInt(1)) || !got[1].Equal(types.NewBigInt(2)) {
		t.Errorf("got %+v", got)
	}
}

func TestIterateAllApprovedProviderIDs_CtxCancelled(t *testing.T) {
	s, _ := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sawErr := false
	for _, err := range s.IterateAllApprovedProviderIDs(ctx) {
		if err != nil {
			sawErr = true
			break
		}
	}
	if !sawErr {
		t.Error("expected cancelled ctx to yield error")
	}
}

func TestIterateAllClientDataSetIds_Success(t *testing.T) {
	s, mc := newTestService(t)
	mc.setViewReply(t, "clientDataSets", []*big.Int{big.NewInt(10), big.NewInt(11)})
	var ids []types.BigInt
	for id, err := range s.IterateAllClientDataSetIds(context.Background(), common.HexToAddress("0xabcd")) {
		if err != nil {
			t.Fatalf("iter err: %v", err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 2 || !ids[0].Equal(types.NewBigInt(10)) || !ids[1].Equal(types.NewBigInt(11)) {
		t.Errorf("got %+v", ids)
	}
}

func TestGetAllClientDataSetIds_CollectsAcrossPages(t *testing.T) {
	s, mc := newTestService(t)
	mc.handlers["clientDataSets"] = func(data []byte) ([]byte, error) {
		args, err := mc.viewABI.Methods["clientDataSets"].Inputs.Unpack(data[4:])
		if err != nil {
			return nil, err
		}
		offset := args[1].(*big.Int).Uint64()
		switch offset {
		case 0:
			ids := make([]*big.Int, defaultIteratePageSize)
			for i := range ids {
				ids[i] = big.NewInt(int64(i + 1))
			}
			return mc.viewABI.Methods["clientDataSets"].Outputs.Pack(ids)
		case defaultIteratePageSize:
			return mc.viewABI.Methods["clientDataSets"].Outputs.Pack([]*big.Int{big.NewInt(101)})
		default:
			return mc.viewABI.Methods["clientDataSets"].Outputs.Pack([]*big.Int{})
		}
	}

	ids, err := s.GetAllClientDataSetIds(context.Background(), common.HexToAddress("0xabcd"))
	if err != nil {
		t.Fatalf("GetAllClientDataSetIds: %v", err)
	}
	if len(ids) != int(defaultIteratePageSize)+1 {
		t.Fatalf("len(ids) = %d, want %d", len(ids), defaultIteratePageSize+1)
	}
	if !ids[0].Equal(types.NewBigInt(1)) || !ids[len(ids)-1].Equal(types.NewBigInt(101)) {
		t.Fatalf("ids boundaries = %s ... %s", ids[0].String(), ids[len(ids)-1].String())
	}
}

func TestGetAllClientDataSets_CollectsAcrossPages(t *testing.T) {
	s, mc := newTestService(t)
	mc.handlers["getClientDataSetsV2"] = func(data []byte) ([]byte, error) {
		args, err := mc.fwssABI.Methods["getClientDataSetsV2"].Inputs.Unpack(data[4:])
		if err != nil {
			return nil, err
		}
		offset := args[1].(*big.Int).Uint64()
		switch offset {
		case 0:
			entries := make([]fwssbind.DataSetInfoViewV2, defaultIteratePageSize)
			for i := range entries {
				entries[i] = dataSetInfoView(int64(i + 1))
			}
			return mc.fwssABI.Methods["getClientDataSetsV2"].Outputs.Pack(entries)
		case defaultIteratePageSize:
			return mc.fwssABI.Methods["getClientDataSetsV2"].Outputs.Pack([]fwssbind.DataSetInfoViewV2{dataSetInfoView(101)})
		default:
			return mc.fwssABI.Methods["getClientDataSetsV2"].Outputs.Pack([]fwssbind.DataSetInfoViewV2{})
		}
	}

	dataSets, err := s.GetAllClientDataSets(context.Background(), common.HexToAddress("0xabcd"))
	if err != nil {
		t.Fatalf("GetAllClientDataSets: %v", err)
	}
	if len(dataSets) != int(defaultIteratePageSize)+1 {
		t.Fatalf("len(dataSets) = %d, want %d", len(dataSets), defaultIteratePageSize+1)
	}
	if !dataSets[0].DataSetID.Equal(types.NewBigInt(1)) || !dataSets[len(dataSets)-1].DataSetID.Equal(types.NewBigInt(101)) {
		t.Fatalf("data set boundaries = %s ... %s", dataSets[0].DataSetID.String(), dataSets[len(dataSets)-1].DataSetID.String())
	}
}

func TestIterateAllClientDataSets_Error(t *testing.T) {
	s, mc := newTestService(t)
	mc.errs["getClientDataSetsV2"] = errors.New("rpc error")
	sawErr := false
	for _, err := range s.IterateAllClientDataSets(context.Background(), common.HexToAddress("0xabcd")) {
		if err != nil {
			sawErr = true
			break
		}
	}
	if !sawErr {
		t.Error("expected rpc error to propagate via iterator")
	}
}
