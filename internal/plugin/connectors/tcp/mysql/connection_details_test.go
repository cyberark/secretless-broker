package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/cyberark/secretless-broker/internal"
)

func TestExpectedFields(t *testing.T) {
	credentials := map[string][]byte{
		"host":     []byte("myhost"),
		"port":     []byte("1234"),
		"username": []byte("myusername"),
		"password": []byte("mypassword"),
		"sslmode":  []byte("disable"),
	}

	expectedConnDetails := ConnectionDetails{
		Host:    "myhost",
		Options: map[string]string{},
		SSLOptions: map[string]string{
			"host":    "myhost",
			"sslmode": "disable",
		},
		// file deepcode ignore HardcodedPassword: This is a test file
		Password: []byte("mypassword"),
		Port:     1234,
		// file deepcode ignore NoHardcodedCredentials: This is a test file
		Username: "myusername",
	}

	actualConnDetails, err := NewConnectionDetails(credentials)
	assert.Nil(t, err)

	if err == nil {
		assert.EqualValues(t, expectedConnDetails, *actualConnDetails)
	}
}

func TestDefaultPort(t *testing.T) {
	credentials := map[string][]byte{
		"host":     []byte("myhost"),
		"username": []byte("myusername"),
		"password": []byte("mypassword"),
	}

	expectedConnDetails := ConnectionDetails{
		Host:     "myhost",
		Port:     DefaultMySQLPort,
		Username: "myusername",
		Password: []byte("mypassword"),
		Options:  map[string]string{},
		SSLOptions: map[string]string{
			"host": "myhost",
		},
	}

	actualConnDetails, err := NewConnectionDetails(credentials)
	assert.Nil(t, err)

	if err == nil {
		assert.EqualValues(t, expectedConnDetails, *actualConnDetails)
	}
}

func TestUnexpectedFieldsAreSavedAsOptions(t *testing.T) {
	credentials := map[string][]byte{
		"host":     []byte("myhost"),
		"port":     []byte("1234"),
		"foo":      []byte("5432"),
		"username": []byte("myusername"),
		"bar":      []byte("data"),
		"password": []byte("mypassword"),
	}

	expectedOptions := map[string]string{
		"foo": "5432",
		"bar": "data",
	}

	actualConnDetails, err := NewConnectionDetails(credentials)
	assert.Nil(t, err)

	if err == nil {
		assert.EqualValues(t, expectedOptions, (*actualConnDetails).Options)
	}
}

func TestDatabaseCredentialPopulatesField(t *testing.T) {
	credentials := map[string][]byte{
		"host":     []byte("myhost"),
		"username": []byte("myusername"),
		"password": []byte("mypassword"),
		"database": []byte("mydb"),
	}

	connDetails, err := NewConnectionDetails(credentials)
	assert.Nil(t, err)
	assert.Equal(t, "mydb", connDetails.Database)
}

func TestDatabaseCredentialNotLeakedIntoOptions(t *testing.T) {
	credentials := map[string][]byte{
		"host":     []byte("myhost"),
		"username": []byte("myusername"),
		"password": []byte("mypassword"),
		"database": []byte("mydb"),
	}

	connDetails, err := NewConnectionDetails(credentials)
	assert.Nil(t, err)
	assert.NotContains(t, connDetails.Options, "database")
}

func TestAddress(t *testing.T) {
	credentials := map[string][]byte{
		"host": []byte("myhost2"),
		"port": []byte("12345"),
	}

	actualConnDetails, err := NewConnectionDetails(credentials)
	assert.Nil(t, err)

	if err == nil {
		assert.EqualValues(t, "myhost2:12345", (*actualConnDetails).Address())
	}
}

func TestZeroizeCredentialsClearsPassword(t *testing.T) {
	credentials := map[string][]byte{
		"host":     []byte("myhost"),
		"username": []byte("myuser"),
		"password": []byte("s3cret"),
		"sslkey":   []byte("mykey"),
	}

	connDetails, err := NewConnectionDetails(credentials)
	assert.Nil(t, err)

	// The caller's map must keep every key so ZeroizeCredentials can reach them.
	assert.Contains(t, credentials, "password")
	assert.Contains(t, credentials, "sslkey")

	internal.ZeroizeCredentials(credentials)

	assert.Equal(t, make([]byte, len("s3cret")), connDetails.Password)
}
