package pdp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestPublicPullRequestJSON(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	legacy := fmt.Sprintf(`{"RecordKeeper":"0x0000000000000000000000000000000000000001","ExtraData":"AQI=","DataSetID":"42","Pieces":[{"PieceCID":{"/":"%s"},"SourceURL":"https://source.example.com/piece/%s"}]}`, pc, pc)
	var req PullRequest
	if err := json.Unmarshal([]byte(legacy), &req); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(req)
	if err != nil || string(got) != legacy {
		t.Fatalf("round trip: %s, %v", got, err)
	}
}

func TestPullRequestJSONRequiresFreshAuthorization(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	req := PullRequest{
		RecordKeeper: common.HexToAddress("0x1"), ExtraData: []byte{1}, FailOnQueueFull: true,
		Pieces: []PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example.com/download/" + pc.String()}},
		Authorization: func(context.Context, AuthorizationRequest) (string, error) {
			t.Fatal("reused original authorizer")
			return "", nil
		},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	again, err := json.Marshal(req)
	if err != nil || req.Authorization != nil || !req.FailOnQueueFull || !bytes.Equal(raw, again) {
		t.Fatalf("unexpected persisted state: %s, %v", again, err)
	}
	var requests int
	client, err := New("https://target.example.com", WithHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		w := httptest.NewRecorder()
		if r.URL.Path == "/version" {
			_, _ = w.WriteString("1.29.5")
			return w.Result(), nil
		}
		defer func() { _ = r.Body.Close() }()
		body, err := io.ReadAll(r.Body)
		if err != nil || bytes.Contains(body, []byte("Authorization")) || r.Header.Get("Authorization") != "FOC-Grant renewed" {
			t.Error("unexpected wire authorization")
		}
		_, _ = w.WriteString(`{"status":"pending"}`)
		return w.Result(), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.PullPieces(t.Context(), req); !errors.Is(err, ErrAuthorization) || requests != 0 {
		t.Fatalf("missing callback: requests=%d, err=%v", requests, err)
	}
	req.Authorization = func(context.Context, AuthorizationRequest) (string, error) {
		return "FOC-Grant renewed", nil
	}
	if result, err := client.PullPieces(t.Context(), req); err != nil || result.Status != PullStatusPending {
		t.Fatalf("resumed pull: %+v, %v", result, err)
	}
}

func TestRestorePublicSourceToRestrictedTarget(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	req := PullRequest{
		RecordKeeper: common.HexToAddress("0x1"), ExtraData: []byte{1}, ReadMode: ReadRestricted,
		Pieces: []PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example.com/public/" + pc.String()}},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var saved PullRequest
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	var probes, posts int
	client, err := New("https://target.example.com", WithHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected source grant")
		}
		switch r.URL.Path {
		case "/version":
			probes++
			_, _ = w.WriteString("1.29.5")
		case "/pdp/piece/pull":
			posts++
			_, _ = w.WriteString(`{"status":"pending"}`)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
		return w.Result(), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.PullPieces(t.Context(), saved); err != nil || probes != 1 || posts != 1 {
		t.Fatalf("restore: probes=%d posts=%d err=%v", probes, posts, err)
	}
}
