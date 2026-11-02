package errors

type CredentialFetchError struct {
	Message string
}

func (e *CredentialFetchError) Error() string { return e.Message }
