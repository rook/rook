/*
Copyright 2020 The Rook Authors. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package osd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/daemon/ceph/osd/kms"
	oposd "github.com/rook/rook/pkg/operator/ceph/cluster/osd"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var luksDump = `LUKS header information
Version:        2
Epoch:          13
Metadata area:  12288 bytes
UUID:           a97525ee-7c30-4f70-89ac-e56d48907cc5
Label:          pvc_name=set1-data-0lmdjp
Subsystem:      ceph_fsid=811e7dc0-ea13-4951-b000-24a8565d0735
Flags:          (no flags)

Data segments:
  0: crypt
        offset: 2097152 [bytes]
        length: (whole device)
        cipher: aes-xts-plain64
        sector: 512 [bytes]

Keyslots:
  0: luks2
        Key:        256 bits
        Priority:   normal
        Cipher:     aes-xts-plain64
        PBKDF:      pbkdf2
        Hash:       sha256
        Iterations: 583190
        Salt:       4f 9d 0d 0b 83 41 2f 47 b4 1f 6b 35 df 89 e0 33
                    c8 bd 27 60 22 a5 f5 02 62 94 a9 92 12 2a 4f c0
        AF stripes: 4000
        Area offset:32768 [bytes]
        Area length:131072 [bytes]
        Digest ID:  0
Tokens:
Digests:
  0: pbkdf2
        Hash:       sha256
        Iterations: 36127
        Salt:       db 98 33 3a d4 15 b6 6c 48 63 6d 7b 33 b0 7e cd
                    ef 90 8d 81 46 37 78 b4 82 37 3b 84 e8 e7 d8 1b
        Digest:     6d 86 96 05 99 4f a9 48 87 54
                    5c ef 4b 99 3b 9d fa 0b 8f 8a`

func TestCloseEncryptedDevice(t *testing.T) {
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if command == "cryptsetup" && args[0] == "--verbose" && args[1] == "luksClose" {
			return "success", nil
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	context := &clusterd.Context{Executor: executor}
	err := CloseEncryptedDevice(context, "/dev/mapper/ceph-43e9efed-0676-4731-b75a-a4c42ece1bb1-xvdbr-block-dmcrypt")
	assert.NoError(t, err)
}

func TestRemoveEncryptionKeySlot(t *testing.T) {
	t.Run("given key slot is active", func(t *testing.T) {
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithTimeout = func(duration time.Duration, command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)
			if command == "cryptsetup" && args[0] == "--verbose" &&
				strings.HasPrefix(args[1], "--key-file=") && args[2] == "luksKillSlot" {
				return "success", nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		context := &clusterd.Context{Executor: executor}
		err := removeEncryptionKeySlot(context, "/dev/mapper/ceph-43e9efed-0676-4731-b75a-a4c42ece1bb1-xvdbr-block-dmcrypt",
			"passphrase", "0")
		assert.NoError(t, err)
	})
	t.Run("given key slot is not active", func(t *testing.T) {
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithTimeout = func(duration time.Duration, command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)

			return "Keyslot 0 is not active", errors.New("Failed")
		}

		context := &clusterd.Context{Executor: executor}
		err := removeEncryptionKeySlot(context, "/dev/mapper/ceph-43e9efed-0676-4731-b75a-a4c42ece1bb1-xvdbr-block-dmcrypt",
			"passphrase", "0")
		assert.NoError(t, err)
	})
}

func TestEnsureEncryptionKey(t *testing.T) {
	t.Run("given passphrase matches with the one in key slot", func(t *testing.T) {
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithTimeout = func(duration time.Duration, command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)
			if command == "cryptsetup" && args[0] == "--verbose" &&
				strings.HasPrefix(args[1], "--key-file=") && strings.HasPrefix(args[2], "--key-slot=") &&
				args[3] == "luksChangeKey" {
				return "success", nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		context := &clusterd.Context{Executor: executor}
		matched, err := ensureEncryptionKey(context, "/dev/mapper/ceph-43e9efed-0676-4731-b75a-a4c42ece1bb1-xvdbr-block-dmcrypt",
			"passphrase", "0")
		assert.NoError(t, err)
		assert.True(t, matched)
	})

	t.Run("given passphrase does not matching with the one in key slot", func(t *testing.T) {
		executor := &exectest.MockExecutor{}

		executor.MockExecuteCommandWithTimeout = func(duration time.Duration, command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)
			return "No key available with this passphrase", errors.New("Failed")
		}

		context := &clusterd.Context{Executor: executor}
		matched, err := ensureEncryptionKey(context, "/dev/mapper/ceph-43e9efed-0676-4731-b75a-a4c42ece1bb1-xvdbr-block-dmcrypt",
			"passphrase", "0")
		assert.NoError(t, err)
		assert.False(t, matched)
	})
}

func TestAddEncryptionKey(t *testing.T) {
	t.Run("given key slot is empty.", func(t *testing.T) {
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithTimeout = func(duration time.Duration, command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)
			if command == "cryptsetup" && args[0] == "--verbose" &&
				strings.HasPrefix(args[1], "--key-file=") && strings.HasPrefix(args[2], "--key-slot=") &&
				args[3] == "luksAddKey" {
				return "success", nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		context := &clusterd.Context{Executor: executor}
		err := addEncryptionKey(context, "/dev/mapper/ceph-43e9efed-0676-4731-b75a-a4c42ece1bb1-xvdbr-block-dmcrypt",
			"passphrase", "newPassphrase", "0")
		assert.NoError(t, err)
	})

	t.Run("given key slot is already filled with newPassphrase.", func(t *testing.T) {
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithTimeout = func(duration time.Duration, command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)
			if command == "cryptsetup" && args[0] == "--verbose" &&
				strings.HasPrefix(args[1], "--key-file=") && strings.HasPrefix(args[2], "--key-slot=") &&
				args[3] == "luksAddKey" {
				return "Key slot 0 is full", errors.New("Failed")
			}
			if command == "cryptsetup" && args[0] == "--verbose" &&
				strings.HasPrefix(args[1], "--key-file=") && strings.HasPrefix(args[2], "--key-slot=") &&
				args[3] == "luksChangeKey" {
				return "success", nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		context := &clusterd.Context{Executor: executor}
		err := addEncryptionKey(context, "/dev/mapper/ceph-43e9efed-0676-4731-b75a-a4c42ece1bb1-xvdbr-block-dmcrypt",
			"passphrase", "newPassphrase", "0")
		assert.NoError(t, err)
	})

	t.Run("given key slot is already filled but does not match with newPassphrase", func(t *testing.T) {
		failedOnce := false
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithTimeout = func(duration time.Duration, command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)
			if command == "cryptsetup" && args[0] == "--verbose" &&
				strings.HasPrefix(args[1], "--key-file=") && strings.HasPrefix(args[2], "--key-slot=") &&
				args[3] == "luksAddKey" {
				if failedOnce {
					return "success", nil
				}
				failedOnce = true
				return "Key slot 0 is full", errors.New("Failed")
			}
			if command == "cryptsetup" && args[0] == "--verbose" &&
				strings.HasPrefix(args[1], "--key-file=") && strings.HasPrefix(args[2], "--key-slot=") &&
				args[3] == "luksChangeKey" {
				return "No key available with this passphrase", errors.New("Failed")
			}
			if command == "cryptsetup" && args[0] == "--verbose" &&
				strings.HasPrefix(args[1], "--key-file=") && args[2] == "luksKillSlot" {
				return "success", nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		context := &clusterd.Context{Executor: executor}
		err := addEncryptionKey(context, "/dev/mapper/ceph-43e9efed-0676-4731-b75a-a4c42ece1bb1-xvdbr-block-dmcrypt",
			"passphrase", "newPassphrase", "0")
		assert.NoError(t, err)
	})
}

func TestDmsetupVersion(t *testing.T) {
	dmsetupOutput := `
Library version:   1.02.154 (2018-12-07)
Driver version:    4.40.0
`
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if command == "dmsetup" && args[0] == "version" {
			return dmsetupOutput, nil
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	context := &clusterd.Context{Executor: executor}
	err := dmsetupVersion(context)
	assert.NoError(t, err)
}

func TestIsCephEncryptedBlock(t *testing.T) {
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if command == cryptsetupBinary && args[0] == "luksDump" {
			return luksDump, nil
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	context := &clusterd.Context{Executor: executor}

	t.Run("different fsid", func(t *testing.T) {
		isCephEncryptedBlock := isCephEncryptedBlock(context, "foo", "/dev/sda1")
		assert.False(t, isCephEncryptedBlock)
	})
	t.Run("same cluster", func(t *testing.T) {
		isCephEncryptedBlock := isCephEncryptedBlock(context, "811e7dc0-ea13-4951-b000-24a8565d0735", "/dev/sda1")
		assert.True(t, isCephEncryptedBlock)
	})
}

func TestKMSDetailsFromEnv(t *testing.T) {
	t.Run("ibm kp - service API key is passed as a credential", func(t *testing.T) {
		t.Setenv(kms.Provider, kms.TypeIBM)
		t.Setenv(kms.IbmKeyProtectInstanceIdKey, "instance-id")
		t.Setenv(kms.IbmKeyProtectServiceApiKey, "env-api-key")

		connectionDetails, credentials, err := kmsDetailsFromEnv(t.TempDir())
		require.NoError(t, err)
		assert.Equal(t, map[string]string{kms.Provider: kms.TypeIBM, kms.IbmKeyProtectInstanceIdKey: "instance-id"}, connectionDetails)
		assert.Equal(t, map[string]string{kms.IbmKeyProtectServiceApiKey: "env-api-key"}, credentials)
	})

	t.Run("ibm kp - service API key env variable is not set", func(t *testing.T) {
		t.Setenv(kms.Provider, kms.TypeIBM)
		t.Setenv(kms.IbmKeyProtectInstanceIdKey, "instance-id")

		_, _, err := kmsDetailsFromEnv(t.TempDir())
		assert.EqualError(t, err, "ibm key protect \"IBM_KP_SERVICE_API_KEY\" environment variable is not set")
	})

	t.Run("kmip - certificates and key files are passed as credentials", func(t *testing.T) {
		kmipDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(kmipDir, kms.KmipCACertFileName), []byte("ca-cert"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(kmipDir, kms.KmipClientCertFileName), []byte("client-cert"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(kmipDir, kms.KmipClientKeyFileName), []byte("client-key"), 0o600))
		t.Setenv("KMIP_"+kms.Provider, kms.TypeKMIP)
		t.Setenv("KMIP_KMIP_ENDPOINT", "pykmip.local:5696")

		connectionDetails, credentials, err := kmsDetailsFromEnv(kmipDir)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{kms.Provider: kms.TypeKMIP, "KMIP_ENDPOINT": "pykmip.local:5696"}, connectionDetails)
		assert.Equal(t, map[string]string{
			kms.KmipCACert:     "ca-cert",
			kms.KmipClientCert: "client-cert",
			kms.KmipClientKey:  "client-key",
		}, credentials)
	})

	t.Run("kmip - certificate file is missing", func(t *testing.T) {
		t.Setenv("KMIP_"+kms.Provider, kms.TypeKMIP)
		t.Setenv("KMIP_KMIP_ENDPOINT", "pykmip.local:5696")

		_, _, err := kmsDetailsFromEnv(t.TempDir())
		assert.ErrorContains(t, err, "failed to read file \"ca.crt\"")
	})
}

// TestSetKEKinEnvIBMKeyProtect checks that the service API key from the pod's environment, kept out
// of the connection details, still reaches the IAM token endpoint.
func TestSetKEKinEnvIBMKeyProtect(t *testing.T) {
	// The IAM token endpoint records the API key it is given, and the Key Protect endpoint returns
	// the key "key", base64 encoded.
	apiKeys := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/identity/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case apiKeys <- r.PostForm.Get("apikey"):
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"access","refresh_token":"refresh","token_type":"Bearer","expires_in":3600,"expiration":%d}`, time.Now().Add(time.Hour).Unix())
	})
	mux.HandleFunc("/api/v2/keys/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"metadata":{"collectionType":"application/vnd.ibm.kms.key+json","collectionTotal":1},"resources":[{"id":"key-id","payload":"a2V5"}]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	t.Setenv(kms.Provider, kms.TypeIBM)
	t.Setenv(kms.IbmKeyProtectInstanceIdKey, "instance-id")
	t.Setenv(kms.IbmKeyProtectServiceApiKey, "env-api-key")
	t.Setenv(kms.IbmKeyProtectBaseUrlKey, server.URL)
	t.Setenv(kms.IbmKeyProtectTokenUrlKey, server.URL)
	t.Setenv(oposd.PVCNameEnvVarName, "pvc")
	// registers the restore of the variable that setKEKinEnv sets
	t.Setenv(oposd.CephVolumeEncryptedKeyEnvVarName, "")

	err := setKEKinEnv(&clusterd.Context{}, &cephclient.ClusterInfo{Context: t.Context()})
	require.NoError(t, err)
	assert.Equal(t, "a2V5", os.Getenv(oposd.CephVolumeEncryptedKeyEnvVarName))
	// The token request completes before setKEKinEnv returns, so its API key is already queued
	select {
	case apiKey := <-apiKeys:
		assert.Equal(t, "env-api-key", apiKey)
	default:
		assert.Fail(t, "no IAM token request")
	}
}
