package conjur

import (
	"fmt"
	l "log"

	plugin_v1 "github.com/cyberark/secretless-broker/internal/plugin/v1"
	providererrors "github.com/cyberark/secretless-broker/internal/providers/errors"
)

type client interface {
	RetrieveSecret(variableID string) ([]byte, error)
	Authenticate(login string) ([]byte, error)
}

func logsAccessToken(c client, login string) {
	token, err := c.Authenticate(login)
	if err != nil {
		l.Printf("could not authenticate '%s': %s", login, err)
		return
	}
	l.Printf("token: %s", token) // want `secret value passed to log.Printf`
}

type k8sAuthenticator interface {
	Authenticate() error
}

func logsAuthenticatorError(a k8sAuthenticator) {
	if err := a.Authenticate(); err != nil {
		l.Printf("could not authenticate: %s", err)
	}
}

func leaks(c client, id string) error {
	secret, err := c.RetrieveSecret(id)
	l.Printf("value: %s", secret) // want `secret value passed to log.Printf`

	value := string(secret)
	fmt.Println(
		"multi-line call",
		value, // want `secret value passed to fmt.Println`
	)
	l.Println(c.RetrieveSecret(id)) // want `secret value passed to log.Println`

	if err != nil {
		return &providererrors.CredentialFetchError{Message: value} // want `secret value used as CredentialFetchError Message`
	}
	return fmt.Errorf("unexpected %s", secret[:4]) // want `secret value passed to fmt.Errorf`
}

func logsResponse(responses map[string]plugin_v1.ProviderResponse, id string) {
	l.Println(responses[id].Value) // want `secret value passed to log.Println`
}

func clean(c client, id string) error {
	secret, err := c.RetrieveSecret(id)
	l.Printf("could not retrieve variable '%s': %s", id, err)
	_ = secret
	return &providererrors.CredentialFetchError{Message: fmt.Sprintf("could not retrieve %s", id)}
}
