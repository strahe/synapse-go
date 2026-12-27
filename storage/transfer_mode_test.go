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
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/pdp"
)

func transferClient(t *testing.T, serve http.HandlerFunc) *pdp.Client {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		serve(rec, req)
		return rec.Result(), nil
	})}
	client, err := pdp.New(testProvider().ServiceURL, pdp.WithHTTPClient(httpClient), pdp.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func rawCreation(t *testing.T, keys, values []string) []byte {
	t.Helper()
	extra, err := createDataSetArgs.Pack(testPayer(), big.NewInt(17), keys, values, make([]byte, 65))
	if err != nil {
		t.Fatal(err)
	}
	return extra
}

func TestRawPDPPreservesCustomReadMetadata(t *testing.T) {
	ctx := t.Context()
	pc := mustPieceInfo(t).CIDv2
	combined, err := encodeCreateAndAddExtraData(rawCreation(t, []string{"read"}, []string{"false"}), []byte{1})
	if err != nil {
		t.Fatal(err)
	}
	var posts int
	var want string
	client := transferClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		posts++
		var body struct{ ExtraData string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.ExtraData != want || r.Header.Get("Authorization") != "" {
			t.Fatalf("changed authorization at %s", r.URL.Path)
		}
		if r.URL.Path == "/pdp/piece/pull" {
			_, _ = fmt.Fprintf(w, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, pc.String())
			return
		}
		w.Header().Set("Location", "/status/"+common.HexToHash("0xabc").Hex())
		w.WriteHeader(http.StatusCreated)
	})
	for _, read := range []string{"true", "re\u017ftricted"} {
		create := rawCreation(t, []string{"read"}, []string{read})
		want = fmt.Sprintf("0x%x", create)
		if _, err := client.CreateDataSet(ctx, testRecordKeeper(), create); err != nil {
			t.Errorf("create with read=%q: %v", read, err)
		}
	}
	want = fmt.Sprintf("0x%x", combined)
	if _, err := client.CreateDataSetAndAddPieces(ctx, testRecordKeeper(), []pdp.AddPieceInput{{PieceCID: pc}}, combined); err != nil {
		t.Errorf("create and add: %v", err)
	}
	req := pdp.PullRequest{
		RecordKeeper: testRecordKeeper(), ExtraData: combined,
		Pieces: []pdp.PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example/piece/" + pc.String()}},
	}
	if _, err := client.PullPieces(ctx, req); err != nil {
		t.Errorf("pull: %v", err)
	}
	if _, err := client.WaitForPullComplete(ctx, req, time.Millisecond, nil); err != nil {
		t.Errorf("wait: %v", err)
	}
	if posts != 5 {
		t.Fatalf("posts=%d, want 5", posts)
	}
}

func TestRawPDPRejectsDottedIInReadModes(t *testing.T) {
	client := transferClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected request to %s", r.URL.Path)
	})
	ctx := t.Context()
	pc := mustPieceInfo(t).CIDv2
	create := rawCreation(t, []string{"read"}, []string{"RESTR\u0130CTED"})
	if _, err := client.CreateDataSet(ctx, testRecordKeeper(), create); !errors.Is(err, pdp.ErrAuthorization) {
		t.Fatalf("create: %v", err)
	}
	combined, err := encodeCreateAndAddExtraData(rawCreation(t, []string{"read"}, []string{"PUBL\u0130C"}), []byte{1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateDataSetAndAddPieces(ctx, testRecordKeeper(), []pdp.AddPieceInput{{PieceCID: pc}}, combined); !errors.Is(err, pdp.ErrAuthorization) {
		t.Fatalf("create and add: %v", err)
	}
	req := pdp.PullRequest{
		RecordKeeper: testRecordKeeper(), ExtraData: create,
		Pieces: []pdp.PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example/piece/" + pc.String()}},
	}
	if _, err := client.PullPieces(ctx, req); !errors.Is(err, pdp.ErrAuthorization) {
		t.Fatalf("pull: %v", err)
	}
}

func TestRestrictedCreationChecksSignedMetadataBeforeSubmission(t *testing.T) {
	ctx := t.Context()
	pc := mustPieceInfo(t).CIDv2
	var probes, submissions int
	client := transferClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			probes++
			_, _ = io.WriteString(w, "1.29.4")
			return
		}
		submissions++
		w.WriteHeader(http.StatusBadRequest)
	})
	target := mustWritableProviderContext(t, client, WithReadMode(ReadRestricted))
	create, _, err := target.signCreateDataSet(ctx, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	combined, err := target.PresignForCommit(ctx, []PieceInput{{PieceCID: pc}})
	if err != nil {
		t.Fatal(err)
	}
	req := pdp.PullRequest{
		RecordKeeper: testRecordKeeper(),
		Pieces:       []pdp.PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example/piece/" + pc.String()}},
		ExtraData:    combined,
	}
	for _, tc := range []struct {
		name   string
		submit func() error
	}{
		{"create", func() error {
			_, err := client.CreateDataSet(ctx, testRecordKeeper(), create)
			return err
		}},
		{"create and add", func() error {
			_, err := client.CreateDataSetAndAddPieces(ctx, testRecordKeeper(), []pdp.AddPieceInput{{PieceCID: pc}}, combined)
			return err
		}},
		{"pull combined", func() error {
			_, err := client.PullPieces(ctx, req)
			return err
		}},
		{"wait with standalone creation", func() error {
			standalone := req
			standalone.ExtraData = create
			_, err := client.WaitForPullComplete(ctx, standalone, time.Millisecond, nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes, submissions = 0, 0
			if err := tc.submit(); !errors.Is(err, pdp.ErrRestrictedUnsupported) || submissions != 0 || probes != 1 {
				t.Fatalf("probes=%d submissions=%d err=%v", probes, submissions, err)
			}
		})
	}
}

func TestRestrictedPullRequiresVersionBeforeGrant(t *testing.T) {
	pc := mustPieceInfo(t).CIDv2
	client := transferClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" || r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected submission or grant")
		}
		w.WriteHeader(http.StatusNotFound)
	})
	id := testID(42)
	_, err := client.PullPiecesWithAuthorization(t.Context(), pdp.PullRequest{
		RecordKeeper: testRecordKeeper(), ExtraData: []byte{1}, DataSetID: &id, ReadMode: pdp.ReadRestricted,
		Pieces:                []pdp.PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example/download/" + pc.String()}},
		AuthorizationRequired: true,
	}, func(context.Context, AuthorizationRequest) (string, error) {
		t.Fatal("authorized unsupported provider")
		return "", nil
	})
	if h, ok := errors.AsType[*pdp.HTTPError](err); !ok || h.StatusCode != http.StatusNotFound {
		t.Fatalf("missing version: %v", err)
	}
}

func TestRestrictedPullFromPublicSource(t *testing.T) {
	ctx := t.Context()
	pc := mustPieceInfo(t).CIDv2
	source := "https://source.example/public/" + pc.String()
	var probes, posts int
	client := transferClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			probes++
			_, _ = io.WriteString(w, "1.29.5")
			return
		}
		posts++
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if r.URL.Path != "/pdp/piece/pull" || r.Header.Get("Authorization") != "" || body["readMode"] != nil || body["ReadMode"] != nil || body["read"] != nil {
			t.Fatal("unexpected pull request")
		}
		_, _ = fmt.Fprintf(w, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, pc.String())
	})
	target := mustWritableProviderContext(t, client, WithReadMode(ReadRestricted))
	combined, err := target.PresignForCommit(ctx, []PieceInput{{PieceCID: pc}})
	if err != nil {
		t.Fatal(err)
	}
	req := PullRequest{Pieces: []cid.Cid{pc}, From: func(cid.Cid) string { return source }, ExtraData: combined}
	if _, err := target.SubmitPull(ctx, req); err != nil {
		t.Fatal(err)
	}
	ref := testDataSetRef(testID(42), testID(7))
	existing := mustWritableDataSetContext(t, client, ref, WithReadMode(ReadRestricted),
		WithFWSSDataSetReader(restrictedSnapshot{defaultTermsReader{ref: ref}}))
	req.ExtraData = []byte{1}
	if _, err := existing.Pull(ctx, req); err != nil {
		t.Fatal(err)
	}
	if probes != 2 || posts != 2 {
		t.Fatalf("probes=%d posts=%d", probes, posts)
	}
}

func TestAuthorizedPullRestoresSignedCreation(t *testing.T) {
	ctx := t.Context()
	pieces := compactTestPieces(t, 2)
	cids := []cid.Cid{pieces[0].PieceCID, pieces[1].PieceCID}
	sources := []pdp.PullPieceInput{
		{PieceCID: cids[0], SourceURL: "https://first.example/download/" + cids[0].String()},
		{PieceCID: cids[1], SourceURL: "https://second.example/download/" + cids[1].String()},
	}
	endpoint := testProvider().ServiceURL + "/pdp/piece/pull"
	var probes, posts, grants int
	var extra []byte
	serve := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			probes++
			if r.Header.Get("Authorization") != "" {
				t.Fatal("sent grant on version check")
			}
			_, _ = io.WriteString(w, "1.29.5")
			return
		}
		posts++
		if r.Method != http.MethodPost || r.URL.String() != endpoint || r.Header.Get("Authorization") != fmt.Sprintf("FOC-Grant try-%d", posts) {
			t.Fatalf("unexpected pull %d at %s", posts, r.URL)
		}
		var body struct {
			RecordKeeper string
			ExtraData    string
			Pieces       []struct{ PieceCID, SourceURL string }
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.RecordKeeper != testRecordKeeper().Hex() || body.ExtraData != fmt.Sprintf("0x%x", extra) || len(body.Pieces) != len(sources) {
			t.Fatal("pull changed creation request")
		}
		for i, p := range body.Pieces {
			if p.PieceCID != sources[i].PieceCID.String() || p.SourceURL != sources[i].SourceURL {
				t.Fatalf("changed piece %d: %+v", i, p)
			}
		}
		_, _ = fmt.Fprintf(w, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"},{"pieceCid":%q,"status":"complete"}]}`, cids[0], cids[1])
	}
	target := mustWritableProviderContext(t, transferClient(t, serve), WithReadMode(ReadRestricted))
	extra, err := target.PresignForCommit(ctx, pieces)
	if err != nil {
		t.Fatal(err)
	}
	authorize := func(_ context.Context, r AuthorizationRequest) (string, error) {
		grants++
		if probes != grants || r.Endpoint != endpoint || r.Operation != AuthorizePull || !slices.Equal(r.Pieces, sources) {
			t.Fatalf("authorization request: %+v, probes=%d grants=%d", r, probes, grants)
		}
		return fmt.Sprintf("FOC-Grant try-%d", grants), nil
	}
	var resolved, progress []cid.Cid
	req := PullRequest{
		Pieces: cids, ExtraData: extra, PullAuthorization: authorize,
		From: func(pc cid.Cid) string {
			i := len(resolved)
			if i >= len(sources) || pc != sources[i].PieceCID {
				t.Fatalf("unexpected source lookup %d for %s", i, pc)
			}
			resolved = append(resolved, pc)
			return sources[i].SourceURL
		},
		OnProgress: func(pc cid.Cid, _ PullStatus) { progress = append(progress, pc) },
	}
	if _, err := target.Pull(ctx, req); err != nil || posts != 1 || !slices.Equal(resolved, cids) || !slices.Equal(progress, cids) {
		t.Fatalf("pull: %v, posts=%d resolved=%v progress=%v", err, posts, resolved, progress)
	}

	raw, err := json.Marshal(pdp.PullRequest{
		RecordKeeper: testRecordKeeper(), ExtraData: extra, Pieces: sources, AuthorizationRequired: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var saved pdp.PullRequest
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	client := transferClient(t, serve)
	if _, err := client.PullPiecesWithAuthorization(ctx, saved, authorize); err != nil || probes != 2 || grants != 2 || posts != 2 {
		t.Fatalf("restore: probes=%d grants=%d posts=%d err=%v", probes, grants, posts, err)
	}
}

func TestRestrictedTransferRedirectPolicy(t *testing.T) {
	ctx := t.Context()
	pc := mustPieceInfo(t).CIDv2
	var redirects int
	tx := common.HexToHash("0xabc")
	client := transferClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			_, _ = io.WriteString(w, "1.29.5")
		case "/moved":
			redirects++
			w.Header().Set("Location", "/status/"+tx.Hex())
			w.WriteHeader(http.StatusCreated)
		default:
			http.Redirect(w, r, "/moved", http.StatusTemporaryRedirect)
		}
	})
	create := func(mode ReadMode) []byte {
		t.Helper()
		target := mustWritableProviderContext(t, client, WithReadMode(mode))
		payload, _, err := target.signCreateDataSet(ctx, "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}
	checkRedirect := func(err error) {
		t.Helper()
		if h, ok := errors.AsType[*pdp.HTTPError](err); !ok || h.StatusCode != http.StatusTemporaryRedirect || redirects != 0 {
			t.Fatalf("redirects=%d err=%v", redirects, err)
		}
	}
	restricted := create(ReadRestricted)
	_, err := client.CreateDataSet(ctx, testRecordKeeper(), restricted)
	checkRedirect(err)
	_, err = client.PullPieces(ctx, pdp.PullRequest{
		RecordKeeper: testRecordKeeper(), ExtraData: restricted,
		Pieces: []pdp.PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example/asset"}},
	})
	checkRedirect(err)
	out, err := client.CreateDataSet(ctx, testRecordKeeper(), create(ReadPublic))
	if err != nil || out.TxHash != tx || redirects != 1 {
		t.Fatalf("public creation: result=%v redirects=%d err=%v", out, redirects, err)
	}
}

func TestPullRejectsConflictingAccessBeforeAuthorization(t *testing.T) {
	ctx := t.Context()
	pc := mustPieceInfo(t).CIDv2
	client := transferClient(t, func(http.ResponseWriter, *http.Request) {
		t.Fatal("unexpected network request")
	})
	public := mustWritableProviderContext(t, client)
	extra, err := public.PresignForCommit(ctx, []PieceInput{{PieceCID: pc}})
	if err != nil {
		t.Fatal(err)
	}
	grant := func(context.Context, AuthorizationRequest) (string, error) {
		t.Fatal("unexpected authorization")
		return "", nil
	}
	source := "https://sp.example/download/" + pc.String()
	custom := rawCreation(t, []string{"read"}, []string{"true"})
	if _, err := public.SubmitPull(ctx, PullRequest{
		Pieces: []cid.Cid{pc}, ExtraData: extra, From: func(cid.Cid) string { return source }, PullAuthorization: grant,
	}); !errors.Is(err, ErrAuthorization) {
		t.Fatalf("authorized source into public data set: %v", err)
	}
	if _, err := client.PullPiecesWithAuthorization(ctx, pdp.PullRequest{
		RecordKeeper: testRecordKeeper(), ExtraData: []byte{1}, ReadMode: pdp.ReadRestricted, AuthorizationRequired: true,
		Pieces: []pdp.PullPieceInput{{PieceCID: pc, SourceURL: source}, {PieceCID: pc, SourceURL: "https://source.example/asset"}},
	}, grant); !errors.Is(err, pdp.ErrAuthorization) {
		t.Fatalf("mixed sources: %v", err)
	}
	for _, tc := range []struct {
		name   string
		extra  []byte
		mode   pdp.ReadMode
		source string
		auth   pdp.AuthorizeFunc
	}{
		{"signed public", extra, "", source, grant},
		{"explicit public", []byte{1}, pdp.ReadPublic, source, grant},
		{"mode mismatch", extra, pdp.ReadRestricted, source, nil},
		{"custom read with explicit mode", custom, pdp.ReadPublic, source, nil},
		{"custom read with grant", custom, "", source, grant},
		{"duplicate read", rawCreation(t, []string{"read", "read"}, []string{"true", "restricted"}), "", source, nil},
		{"restricted CDN", rawCreation(t, []string{"read", "withCDN"}, []string{"restricted", ""}), "", source, nil},
		{"insecure source", []byte{1}, pdp.ReadRestricted, "http://sp.example/asset", nil},
		{"embedded grant", []byte{1}, pdp.ReadRestricted, "https://user:pass@sp.example/asset", nil},
		{"invalid mode", []byte{1}, "unknown", source, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := pdp.PullRequest{
				RecordKeeper: testRecordKeeper(), ExtraData: tc.extra, ReadMode: tc.mode, AuthorizationRequired: tc.auth != nil,
				Pieces: []pdp.PullPieceInput{{PieceCID: pc, SourceURL: tc.source}},
			}
			var err error
			if tc.auth == nil {
				_, err = client.PullPieces(ctx, req)
			} else {
				_, err = client.PullPiecesWithAuthorization(ctx, req, tc.auth)
			}
			if !errors.Is(err, pdp.ErrAuthorization) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}
