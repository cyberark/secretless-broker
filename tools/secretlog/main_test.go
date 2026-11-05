package main

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), analyzer,
		"github.com/cyberark/secretless-broker/internal/providers/conjur",
		"github.com/cyberark/secretless-broker/internal/providers/keychain",
	)
}
