// Package fwssauth decodes FWSS data set creation authorizations.
package fwssauth

import (
	"errors"
	"math/big"
	"strings"
	"unicode"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

var (
	CreateDataSet          = MustArguments("address", "uint256", "string[]", "string[]", "bytes")
	CreateDataSetWithTerms = MustArguments("address", "uint256", "string[]", "string[]", "bytes", "bytes32")
	CreateAndAdd           = MustArguments("bytes", "bytes")
	ErrUnknownReadMode     = errors.New("read must be public or restricted")
)

func MustArguments(typeNames ...string) abi.Arguments {
	args := make(abi.Arguments, len(typeNames))
	for i, typeName := range typeNames {
		t, err := abi.NewType(typeName, "", nil)
		if err != nil {
			panic("fwssauth: invalid ABI type " + typeName + ": " + err.Error()) //nolint:forbidigo // Static ABI definitions only.
		}
		args[i] = abi.Argument{Type: t}
	}
	return args
}

func ParseReadMode(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "public", nil
	}
	mode := strings.ToLower(value)
	if mode != "public" && mode != "restricted" {
		return "", ErrUnknownReadMode
	}
	for _, r := range value {
		if r > unicode.MaxASCII {
			return "", errors.New("read modes public and restricted must use ASCII letters")
		}
	}
	return mode, nil
}

type Creation struct {
	Payer           common.Address
	ClientDataSetID *big.Int
	StorageTermsID  [32]byte
	WithCDN         bool
	ReadMode        string
	AddPayload      []byte
}

// DecodeCreation recognizes both standalone and combined FWSS payloads.
// It returns (nil, nil) for unknown encodings, and an error for recognized
// authorizations with inconsistent retrieval metadata.
func DecodeCreation(extraData []byte) (*Creation, error) {
	if outer, err := CreateAndAdd.Unpack(extraData); err == nil {
		creation, err := decodePayload(outer[0].([]byte))
		if err != nil {
			return nil, err
		}
		if creation != nil {
			creation.AddPayload = outer[1].([]byte)
			return creation, nil
		}
	}
	return decodePayload(extraData)
}

func decodePayload(payload []byte) (*Creation, error) {
	if len(payload) < 160 {
		return nil, nil
	}
	// FWSS distinguishes the two ABI heads by the metadata keys offset.
	args := CreateDataSet
	switch [32]byte(payload[64:96]) {
	case [32]byte{31: 160}:
	case [32]byte{31: 192}:
		args = CreateDataSetWithTerms
	default:
		return nil, nil
	}
	fields, err := args.Unpack(payload)
	if err != nil {
		return nil, nil
	}
	creation := &Creation{Payer: fields[0].(common.Address), ClientDataSetID: fields[1].(*big.Int)}
	if len(fields) == 6 {
		creation.StorageTermsID = fields[5].([32]byte)
	}
	keys, values := fields[2].([]string), fields[3].([]string)
	if len(keys) != len(values) {
		return nil, errors.New("invalid create-dataset metadata")
	}
	var read string
	var hasRead bool
	for i, key := range keys {
		switch key {
		case "withCDN":
			if creation.WithCDN || values[i] != "" {
				return nil, errors.New("invalid withCDN marker in extraData")
			}
			creation.WithCDN = true
		case "read":
			if hasRead {
				return nil, errors.New("duplicate read key in extraData")
			}
			hasRead = true
			read = values[i]
		}
	}
	creation.ReadMode, err = ParseReadMode(read)
	if err != nil {
		return nil, err
	}
	if creation.ReadMode == "restricted" && creation.WithCDN {
		return nil, errors.New("restricted data sets cannot use CDN")
	}
	return creation, nil
}
