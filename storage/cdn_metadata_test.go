package storage

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/strahe/synapse-go/costs"
)

func TestDisabledCDNRejectsMarkerBeforeSelection(t *testing.T) {
	svc := newTestService()
	svc.defaultWithCDN = true
	svc.contextSelector = &fakeContextSelector{}
	svc.contextResolver = &fakeContextResolver{}
	svc.resolver = &fakeResolver{}
	for _, value := range []string{"", "false", "true"} {
		metadata := map[string]string{"withCDN": value}
		_, err := newProviderContext(testProvider(), &fakePDPProviderClient{}, nil, WithDataSetMetadata(metadata), WithCDN(false))
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("context with marker %q: %v", value, err)
		}
		_, err = svc.NewProviderContext(t.Context(), testProvider().ID, NewProviderContextOptions{
			DataSetMetadata: metadata, WithCDN: new(false),
		})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("resolve with marker %q: %v", value, err)
		}
		_, err = svc.SelectUploadContexts(t.Context(), SelectUploadContextsOptions{
			Copies: 1, DataSetMetadata: metadata, WithCDN: new(false),
		})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("select with marker %q: %v", value, err)
		}
		_, err = svc.Upload(t.Context(), strings.NewReader("data"), &UploadOptions{
			Copies: 1, DataSetMetadata: metadata, WithCDN: new(false),
		})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("upload with marker %q: %v", value, err)
		}
	}
}

func TestCDNContextMatchesQuoteBatchAndSignature(t *testing.T) {
	svc := newTestService()
	svc.defaultWithCDN = true
	calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
	svc.costCalc = calc
	input := map[string]string{"withCDN": "false", "source": "app"}
	want := map[string]string{"withCDN": "", "source": "app"}
	resolved, err := svc.resolveSelectUploadContextsOptions(SelectUploadContextsOptions{Copies: 1, DataSetMetadata: input})
	if err != nil || !*resolved.WithCDN || !maps.Equal(resolved.DataSetMetadata, want) {
		t.Fatalf("resolved options = %+v, error = %v", resolved, err)
	}
	target := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithDataSetMetadata(input), WithCDN(true), WithFWSSDataSetReader(defaultTermsReader{}))
	if !maps.Equal(target.DataSetMetadata(), want) || input["withCDN"] != "false" {
		t.Fatalf("context metadata=%v, caller input=%v", target.DataSetMetadata(), input)
	}
	other := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithCDN(true), WithDataSetMetadata(map[string]string{"source": "app"}))
	key, _, err := uploadTargetKey(target)
	if err != nil {
		t.Fatal(err)
	}
	if otherKey, _, err := uploadTargetKey(other); err != nil || otherKey != key {
		t.Fatalf("equivalent CDN targets have different batch keys: %q, %q, error=%v", key, otherKey, err)
	}
	if _, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{128}, Contexts: []StorageContext{target}}); err != nil || !calc.gotRefs[0].WithCDN {
		t.Fatalf("CDN missing from quote refs=%v err=%v", calc.gotRefs, err)
	}
	payload, _, err := target.signCreateDataSet(t.Context(), "create", nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := createDataSetArgs.Unpack(payload)
	if err != nil {
		t.Fatal(err)
	}
	if keys, values := decoded[2].([]string), decoded[3].([]string); len(keys) != 2 || keys[1] != "withCDN" || values[1] != "" {
		t.Fatalf("signed metadata=%v %v", keys, values)
	}
}
