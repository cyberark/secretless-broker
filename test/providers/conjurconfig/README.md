# Conjur provider configuration error tests

IT-10, IT-11 and FF-20: a broken Conjur configuration is reported at the first
request that needs Conjur, as a `config_invalid` error that names what to fix.
The broker keeps running, and services that don't use Conjur are unaffected.

The broker runs in-process, with the real providers and a real listener, and
there is no Conjur server: each failure happens before the provider makes a
network call. One service is backed by Conjur and the other by a literal, which
stands in for a keychain-backed service.

| Test | `.conjurrc` / environment | Expected `message` |
| --- | --- | --- |
| `TestIT10_MissingConjurrc_ListenerStaysBound` | no `.conjurrc`, nothing in the environment | names the path searched, `CONJUR_APPLIANCE_URL` and `CONJUR_ACCOUNT` |
| `TestIT11_MissingRequiredField_NamesField` | `.conjurrc` without `account` | names `account` and `CONJUR_ACCOUNT` |
| `TestIT11_InvalidYAML_NamesFile` | `.conjurrc` is not valid YAML | names the file and says it is not valid YAML |
| `TestFF20_HTTPApplianceURL_MustUseHTTPS` | `appliance_url: http://...` | `must use https://` |

After each error the tests check that the listener still accepts connections
and that the other service still injects its credential.

```sh
./start && ./test && ./stop
# or, without Docker:
go test -tags integration ./test/providers/conjurconfig -run 'TestIT10|TestIT11|TestFF20'
```
