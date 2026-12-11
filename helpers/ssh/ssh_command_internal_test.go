//go:build !integration

package ssh

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cryptossh "golang.org/x/crypto/ssh"
)

const (
	dsaTraditionalPEM = `-----BEGIN DSA PRIVATE KEY-----
MIIBygIBAAKBgQCjQLlwRiSrl2xOZhngT6N0NpM2pl3mrS7QOjQbHnfGNxAl4dar
fmvM7quGAxs0JcvDUze4OYEga0GkfHD3PlZetDw5hUU3t94CGBnjbUiQ/7gLXylW
XmbWzolx7U7BvNJ4CyJ2V0xuUtP+4JX7FdOD0UrR22aPYijYl+cj1ouzTwIdAPEX
cjk5fevBDP+neA3e78hQesQNmVNbqzrFeAUCgYA0MUDotwgXlsXCvblLCf3LFrIj
WsWncaF/nbvciAMRfqqZVNK0rlhjwdWsOb0X8dQqb9icLvRlP4S0cGTHUQEJrH+V
bEGUUH707f6rENM9RvyHj5hlEx0Drdgfd/c2LyUN8qmw3NUAtve/HGOX93EkSm65
iOZEsWRiN2RGVmmKQQKBgHtTT3UFlkGj/8Js/K8ZOAZ2nt59lMnADpq3La7HzsFv
GXquvxwOQMkr4X8uoKcooSKCmK9zSf2fewggNRsmLsPQYT1HsJBIS24wjxET5u5C
ffhsoSrdylsa2lmxuqru8Z9S8dG3PFih+0jpxtcTPIaA3UnM6/BozEhSMVmocvCS
AhwC7PABuWCMckqQ6Bd4WOprsb4cpi5YnTrJAUbV
-----END DSA PRIVATE KEY-----`

	dsaPKCS8PEM = `-----BEGIN PRIVATE KEY-----
MIIBWgIBADCCATMGByqGSM44BAEwggEmAoGBAKNAuXBGJKuXbE5mGeBPo3Q2kzam
XeatLtA6NBsed8Y3ECXh1qt+a8zuq4YDGzQly8NTN7g5gSBrQaR8cPc+Vl60PDmF
RTe33gIYGeNtSJD/uAtfKVZeZtbOiXHtTsG80ngLInZXTG5S0/7glfsV04PRStHb
Zo9iKNiX5yPWi7NPAh0A8RdyOTl968EM/6d4Dd7vyFB6xA2ZU1urOsV4BQKBgDQx
QOi3CBeWxcK9uUsJ/csWsiNaxadxoX+du9yIAxF+qplU0rSuWGPB1aw5vRfx1Cpv
2Jwu9GU/hLRwZMdRAQmsf5VsQZRQfvTt/qsQ0z1G/IePmGUTHQOt2B939zYvJQ3y
qbDc1QC2978cY5f3cSRKbrmI5kSxZGI3ZEZWaYpBBB4CHALs8AG5YIxySpDoF3hY
6muxvhymLlidOskBRtU=
-----END PRIVATE KEY-----`

	dsaOpenSSHPEM = `-----BEGIN OPENSSH PRIVATE KEY-----
b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAHwAAAAdz
c2gtZHNzAAAAAQEAAAABAQAAAAEBAAAAAQEAAAAsTAnB6kwJweoAAAAHc3NoLWRz
cwAAABVkdW1teS1wYWRkaW5nLW9yLXJlc3Q=
-----END OPENSSH PRIVATE KEY-----`

	malformedECDSAPEM = `-----BEGIN EC PRIVATE KEY-----
MIIBuwIBAAKBgQC8o43x2T61b6cb8eTzY03c4Y1v1234567890abcdefghijklmn
-----END EC PRIVATE KEY-----`

	malformedPKCS8PEM = `-----BEGIN PRIVATE KEY-----
MIIBuwIBAAKBgQC8o43x2T61b6cb8eTzY03c4Y1v1234567890abcdefghijklmn
-----END PRIVATE KEY-----`
)

func TestClient_GetSSHKey(t *testing.T) {
	tempDir := t.TempDir()

	validKeyFile := filepath.Join(tempDir, "valid_key")
	require.NoError(t, os.WriteFile(validKeyFile, []byte(TestSSHKeyPair.PrivateKey), 0o600))

	dsaTradFile := filepath.Join(tempDir, "id_dsa_trad")
	require.NoError(t, os.WriteFile(dsaTradFile, []byte(dsaTraditionalPEM), 0o600))

	dsaPKCS8File := filepath.Join(tempDir, "id_dsa_pkcs8")
	require.NoError(t, os.WriteFile(dsaPKCS8File, []byte(dsaPKCS8PEM), 0o600))

	dsaOpenSSHFile := filepath.Join(tempDir, "id_dsa_openssh")
	require.NoError(t, os.WriteFile(dsaOpenSSHFile, []byte(dsaOpenSSHPEM), 0o600))

	malformedECDSAFile := filepath.Join(tempDir, "id_ecdsa_malformed")
	require.NoError(t, os.WriteFile(malformedECDSAFile, []byte(malformedECDSAPEM), 0o600))

	client := &Client{}

	t.Run("valid key parses successfully", func(t *testing.T) {
		signer, err := client.getSSHKey(validKeyFile)
		require.NoError(t, err)
		assert.NotNil(t, signer)
	})

	t.Run("traditional DSA key returns descriptive error", func(t *testing.T) {
		signer, err := client.getSSHKey(dsaTradFile)
		require.Error(t, err)
		assert.Nil(t, signer)
		assert.Contains(t, err.Error(), "parsing SSH key: DSA keys are no longer supported; use RSA, ECDSA, or Ed25519")
	})

	t.Run("PKCS#8 DSA key returns descriptive error", func(t *testing.T) {
		signer, err := client.getSSHKey(dsaPKCS8File)
		require.Error(t, err)
		assert.Nil(t, signer)
		assert.Contains(t, err.Error(), "parsing SSH key: DSA keys are no longer supported; use RSA, ECDSA, or Ed25519")
	})

	t.Run("OpenSSH format DSA key returns descriptive error", func(t *testing.T) {
		signer, err := client.getSSHKey(dsaOpenSSHFile)
		require.Error(t, err)
		assert.Nil(t, signer)
		assert.Contains(t, err.Error(), "parsing SSH key: DSA keys are no longer supported; use RSA, ECDSA, or Ed25519")
	})

	t.Run("malformed ECDSA key returns generic parse error without DSA deprecation message", func(t *testing.T) {
		signer, err := client.getSSHKey(malformedECDSAFile)
		require.Error(t, err)
		assert.Nil(t, signer)
		assert.NotContains(t, err.Error(), "DSA keys are no longer supported")
	})

	t.Run("non-existent file returns os error", func(t *testing.T) {
		signer, err := client.getSSHKey(filepath.Join(tempDir, "missing"))
		require.Error(t, err)
		assert.Nil(t, signer)
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestIsDSAKeyError(t *testing.T) {
	_, errMalformedPKCS8 := cryptossh.ParsePrivateKey([]byte(malformedPKCS8PEM))
	require.Error(t, errMalformedPKCS8)

	tests := map[string]struct {
		buf      []byte
		err      error
		expected bool
	}{
		"malformed PKCS#8 key does not match DSA": {
			buf:      []byte(malformedPKCS8PEM),
			err:      errMalformedPKCS8,
			expected: false,
		},
		"non-PEM data returns false": {
			buf:      []byte("non-pem-data"),
			err:      errors.New("ssh: no key found"),
			expected: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, isDSAKeyError(tc.buf, tc.err))
		})
	}
}
