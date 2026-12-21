package interop_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	fee "github.com/filecoin-project/go-fee"
	"github.com/ipfs/go-cid"
	unixfs "github.com/ipfs/go-unixfsnode/data/builder/quick"
	car "github.com/ipld/go-car/v2"
	carstorage "github.com/ipld/go-car/v2/storage"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"

	"github.com/strahe/go-keysmith"
	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/signer"
)

const plaintext = "restricted Filecoin piece"

// The inner CAR wraps a named UnixFS file. The outer CAR holds one raw file.
func fileCAR(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	ls := cidlink.DefaultLinkSystem()
	mem := new(cidlink.Memory)
	ls.StorageWriteOpener = mem.OpenWrite
	var blocks []cid.Cid
	err := unixfs.Store(&ls, func(b *unixfs.Builder) error {
		file := b.NewBytesFile(data)
		if name != "" {
			dir := b.NewMapDirectory(map[string]unixfs.Node{name: file})
			blocks = append(blocks, dir.Link().(cidlink.Link).Cid)
		}
		blocks = append(blocks, file.Link().(cidlink.Link).Cid)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	writer, err := carstorage.NewWritable(&out, blocks[:1], car.WriteAsCarV1(true))
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range blocks {
		if err := writer.Put(t.Context(), block.KeyString(), mem.Bag[string(block.Hash())]); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Finalize(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func innerCAR(t *testing.T) []byte {
	t.Helper()
	return fileCAR(t, "message.txt", []byte(plaintext))
}

func openCAR(t *testing.T, data []byte) []byte {
	t.Helper()
	reader, err := car.NewBlockReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	block, err := reader.Next()
	if err != nil || len(reader.Roots) != 1 || !reader.Roots[0].Equals(block.Cid()) {
		t.Fatalf("invalid CAR root: %v", err)
	}
	if _, err = reader.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected a single CAR block, got %v", err)
	}
	return block.RawData()
}

type fixture struct {
	root   *keysmith.GroupKey
	signer keysmith.Signer
	claims keysmith.ClaimChain
	now    time.Time
	object
}

type object struct {
	piece  []byte
	cid    cid.Cid
	labels keysmith.ClaimLabels
}

func newFixture(t *testing.T, wallet *signer.Secp256k1Signer, now time.Time) *fixture {
	t.Helper()
	account := keysmith.Address(wallet.EVMAddress())
	sign := keysmith.SignerFunc(func(ctx context.Context, req keysmith.SignRequest) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		digest := req.Digest()
		return wallet.SignHash(digest[:])
	})
	root, err := keysmith.DeriveGroupKey(t.Context(), sign, keysmith.GroupKeyRef{
		Owner: account, GroupKeyID: keysmith.NewGroupKeyID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(root.Destroy)
	start := now
	if start.IsZero() {
		start = time.Now()
	}
	claims, held, err := root.IssueClaim(t.Context(), sign, keysmith.RootClaimOptions{
		ClaimSpec: keysmith.ClaimSpec{Bearer: account, Now: start},
		ChainID:   uint64(chain.Calibration.ChainID()), Expires: start.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	held.Destroy()
	f := &fixture{root: root, signer: sign, claims: claims, now: now}
	f.object = f.seal(t)
	return f
}

func (f *fixture) metadata() map[string]string {
	md := f.root.DataSetMetadata()
	md["foc/enc"] = "1"
	return md
}

func (f *fixture) seal(t *testing.T) object {
	t.Helper()
	key, labels, err := f.root.NewPiece(keysmith.GroupPath{})
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	inner := innerCAR(t)
	r, _, err := fee.EncryptWithCEK(bytes.NewReader(inner), key, nil, fee.WithAppMetadata(labels.AppMetadata()), fee.WithPlaintextLength(int64(len(inner))))
	if err != nil {
		t.Fatal(err)
	}
	envelope := readAll(t, r)
	outer := fileCAR(t, "", envelope)
	info, err := piece.CalculateFromBytes(outer)
	if err != nil {
		t.Fatal(err)
	}
	return object{piece: outer, cid: info.CIDv2, labels: labels.ClaimLabels()}
}

func readAll(t *testing.T, r io.ReadCloser) []byte {
	t.Helper()
	data, err := io.ReadAll(r)
	if err := errors.Join(err, r.Close()); err != nil {
		t.Fatal(err)
	}
	return data
}

func (f *fixture) check(t *testing.T, body []byte) {
	t.Helper()
	if !bytes.Equal(body, f.piece) {
		t.Fatal("downloaded piece differs from the upload")
	}
	env := openCAR(t, body)
	md, err := fee.AppMetadata(bytes.NewReader(env), int64(len(env)))
	if err != nil {
		t.Fatal(err)
	}
	labels, err := keysmith.ParsePieceLabels(md)
	if err != nil {
		t.Fatal(err)
	}
	key, err := f.root.OpenPiece(labels)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	reader, err := fee.DecryptWithCEK(bytes.NewReader(env), key)
	if err != nil {
		t.Fatal(err)
	}
	if closer, ok := reader.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	inner, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(inner, innerCAR(t)) {
		t.Fatal("unexpected plaintext")
	}
}

func verify(header string, piece object, network int64, now time.Time) error {
	raw, ok := strings.CutPrefix(header, "FOC-Grant ")
	if !ok {
		return errors.New("missing grant")
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return err
	}
	_, err = keysmith.VerifyPresentation(payload, keysmith.VerifyOptions{
		PieceCID: piece.cid.Bytes(), Piece: piece.labels, ChainID: uint64(network), Now: now,
	})
	return err
}

func localFixture(t *testing.T) (*signer.Secp256k1Signer, *fixture) {
	t.Helper()
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	wallet, err := signer.NewSecp256k1Signer(key)
	if err != nil {
		t.Fatal(err)
	}
	return wallet, newFixture(t, wallet, time.Unix(1_800_000_000, 0))
}

func TestRestrictedPiece(t *testing.T) {
	_, f := localFixture(t)
	f.check(t, f.piece)
	second := f.seal(t)
	opts := keysmith.HeaderOptions{Now: f.now}
	header, err := f.claims.AuthorizationHeader(t.Context(), f.signer, f.cid.Bytes(), opts)
	if err != nil {
		t.Fatal(err)
	}
	network := chain.Calibration.ChainID()
	if err := verify(header, f.object, network, f.now); err != nil {
		t.Fatal(err)
	}
	if err := verify(header, second, network, f.now); !errors.Is(err, keysmith.ErrPieceMismatch) {
		t.Fatalf("wrong CID: %v", err)
	}
	if err := verify(header, f.object, chain.Mainnet.ChainID(), f.now); !errors.Is(err, keysmith.ErrNotCovered) {
		t.Fatalf("wrong network: %v", err)
	}
	if err := verify(header, f.object, network, f.now.Add(10*time.Minute)); !errors.Is(err, keysmith.ErrExpired) {
		t.Fatalf("expired header: %v", err)
	}
}
