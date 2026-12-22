package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/strahe/synapse-go/piece"
)

func TestPublicDownloadOptionsJSON(t *testing.T) {
	for _, legacy := range []string{
		`{"Context":null,"URL":"https://source.example.com/piece/1","DataSetID":null}`,
		`{"Context":null,"URL":"","DataSetID":"42"}`,
	} {
		opts := DownloadOptions{Authorization: func(context.Context, AuthorizationRequest) (string, error) {
			t.Fatal("unexpected authorization")
			return "", nil
		}}
		if err := json.Unmarshal([]byte(legacy), &opts); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(opts)
		if err != nil || string(got) != legacy || opts.Authorization != nil {
			t.Fatalf("round trip: %s, %v", got, err)
		}
	}
}

func TestDownloadOptionsJSONRequiresFreshAuthorization(t *testing.T) {
	data := []byte("original encrypted bytes")
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	url := "https://source.example.com/download/" + info.CIDv2.String()
	var requests int
	svc := mustNewService(t, Options{HTTPClient: &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != url || req.Header.Get("Authorization") != "FOC-Grant renewed" {
			t.Error("unexpected authorization or destination")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data))}, nil
	})}})
	for _, opts := range []DownloadOptions{{DataSetID: new(testID(42))}, {URL: url}} {
		opts.Authorization = func(context.Context, AuthorizationRequest) (string, error) {
			t.Fatal("unexpected original authorizer")
			return "", nil
		}
		raw, err := json.Marshal(opts)
		if err != nil {
			t.Fatal(err)
		}
		var restored DownloadOptions
		if err := json.Unmarshal(raw, &restored); err != nil {
			t.Fatal(err)
		}
		again, err := json.Marshal(restored)
		if err != nil || !bytes.Equal(raw, again) || restored.Authorization != nil {
			t.Fatalf("restored authorization state: %s, %v", again, err)
		}
		if _, err := svc.Download(t.Context(), info.CIDv2, &restored); !errors.Is(err, ErrAuthorization) || requests != 0 {
			t.Fatalf("missing authorization: requests=%d err=%v", requests, err)
		}
		if restored.URL == "" {
			continue
		}
		restored.Authorization = func(context.Context, AuthorizationRequest) (string, error) {
			return "FOC-Grant renewed", nil
		}
		body, err := svc.Download(t.Context(), info.CIDv2, &restored)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil || !bytes.Equal(data, got) || requests != 1 {
			t.Fatalf("resumed download: requests=%d err=%v", requests, err)
		}
	}
}
