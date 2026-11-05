package keychain

import "log"

func GetGenericPassword(service, account string) ([]byte, error) {
	return nil, nil
}

func GetValue(service, account string) ([]byte, error) {
	password, err := GetGenericPassword(service, account)
	if err != nil {
		log.Printf("could not read %s#%s: %s", service, account, err)
		return nil, err
	}
	log.Printf("password: %s", password) // want `secret value passed to log.Printf`
	return password, nil
}
