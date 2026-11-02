package main

import (
	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	"github.com/cyberark/secretless-broker/internal/providers/conjur"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
	"github.com/cyberark/secretless-broker/internal/providers/keychain"
)

// The analyzer matches these by import path, name and result type, and its
// testdata copies them. This file stops compiling if the real code changes
// them, so that the analyzer and its testdata are updated with it.
var (
	_ = plugin_v1.ProviderResponse{Value: []byte{}}
	_ = providererrors.CredentialFetchError{Message: ""}
	_ = returnsSecret(conjur.ConjurClient.RetrieveSecret)
	_ = returnsSecret(conjur.ConjurClient.Authenticate)
	_ = returnsSecret(keychain.GetGenericPassword)
)

func returnsSecret[R, A any](func(R, A) ([]byte, error)) bool { return true }
