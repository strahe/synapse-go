package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/ipfs/go-cid"
)

func TestPublicDownloadOptionsJSON(t *testing.T) {
	for _, legacy := range []string{
		`{"Context":null,"URL":"","DataSetID":null}`,
		`{"Context":null,"URL":"https://source.example.com/piece/1","DataSetID":null}`,
		`{"Context":null,"URL":"","DataSetID":"42"}`,
	} {
		var opts DownloadOptions
		if err := json.Unmarshal([]byte(legacy), &opts); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(opts)
		if err != nil || string(got) != legacy || opts.AuthorizationRequired {
			t.Fatalf("round trip: %s, %v", got, err)
		}
	}
}

func TestDownloadOptionsJSONJobs(t *testing.T) {
	type job struct {
		JobID    string
		PieceCID cid.Cid
		Receiver string
	}
	type embedded struct {
		job
		DownloadOptions
	}
	type named struct {
		job
		Options DownloadOptions
	}
	const base = "https://source.example.com"
	pc := mustPieceInfo(t).CIDv2
	task := job{JobID: "job", PieceCID: pc, Receiver: base}
	fields := fmt.Sprintf(`"JobID":"job","PieceCID":{"/":"%s"},"Receiver":"%s"`, pc, base)
	for _, required := range []bool{false, true} {
		opts := DownloadOptions{URL: base + "/download/" + pc.String(), AuthorizationRequired: required}
		options := fmt.Sprintf(`"Context":null,"URL":"%s","DataSetID":null`, opts.URL)
		if required {
			options += `,"AuthorizationRequired":true`
		}
		checkDownloadJobJSON(t, embedded{task, opts}, "{"+fields+","+options+"}")
		checkDownloadJobJSON(t, named{task, opts}, "{"+fields+`,"Options":{`+options+"}}")
	}
}

func checkDownloadJobJSON[T comparable](t *testing.T, want T, saved string) {
	t.Helper()
	raw, err := json.Marshal(want)
	if err != nil || string(raw) != saved {
		t.Errorf("saved job: %s, %v", raw, err)
	}
	var restored T
	if err := json.Unmarshal([]byte(saved), &restored); err != nil || restored != want {
		t.Fatalf("restored job: %+v, %v", restored, err)
	}
}

func TestDownloadOptionsJSONContext(t *testing.T) {
	type source struct {
		DownloadContext `json:"-"`
		ProviderID      int
	}
	const legacy = `{"Context":{"ProviderID":17},"URL":"","DataSetID":null}`
	ctx := &source{DownloadContext: fakeDownloadContext{}}
	opts := DownloadOptions{Context: ctx}
	if err := json.Unmarshal([]byte(legacy), &opts); err != nil || opts.Context != ctx || ctx.ProviderID != 17 {
		t.Fatalf("restore context: %+v, %v", opts, err)
	}
	raw, err := json.Marshal(opts)
	if err != nil || string(raw) != legacy {
		t.Fatalf("saved context: %s, %v", raw, err)
	}
}

func TestDownloadOptionsJSONRequiresFreshAuthorization(t *testing.T) {
	type unused struct {
		AuthorizedDownloadContext
		AuthorizedDataSetDownloader
	}
	pc := mustPieceInfo(t).CIDv2
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected request")
		return nil, nil
	})}
	svc := mustNewService(t, Options{DataSetDownloader: unused{}, HTTPClient: client})
	authorize := func(context.Context, AuthorizationRequest) (string, error) {
		t.Fatal("unexpected callback")
		return "", nil
	}
	for name, opts := range map[string]DownloadOptions{
		"context":  {Context: &unused{}},
		"data set": {DataSetID: new(testID(42))},
		"URL":      {URL: "https://source.example.com/download/" + pc.String()},
	} {
		t.Run(name, func(t *testing.T) {
			if body, err := svc.DownloadWithAuthorization(t.Context(), pc, &opts, authorize); body != nil || !errors.Is(err, ErrAuthorization) {
				t.Fatalf("unmarked download: body=%v, err=%v", body, err)
			}
			if body, err := svc.DownloadWithAuthorization(t.Context(), pc, &opts, nil); body != nil || !errors.Is(err, ErrAuthorization) {
				t.Fatalf("unmarked download with nil callback: body=%v, err=%v", body, err)
			}
			opts.AuthorizationRequired = true
			restored := restoreDownloadOptions(t, opts)
			if body, err := svc.Download(t.Context(), pc, &restored); body != nil || !errors.Is(err, ErrAuthorization) {
				t.Fatalf("missing authorization: body=%v, err=%v", body, err)
			}
			if body, err := svc.DownloadWithAuthorization(t.Context(), pc, &restored, nil); body != nil || !errors.Is(err, ErrAuthorization) {
				t.Fatalf("nil callback: body=%v, err=%v", body, err)
			}
		})
	}
}

func restoreDownloadOptions(t *testing.T, opts DownloadOptions) DownloadOptions {
	t.Helper()
	raw, err := json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	restored := DownloadOptions{Context: opts.Context}
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	again, err := json.Marshal(restored)
	if err != nil || !bytes.Equal(raw, again) || !restored.AuthorizationRequired {
		t.Fatalf("restored authorization state: %s, %v", again, err)
	}
	return restored
}
