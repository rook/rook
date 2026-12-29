/*
Copyright 2022 The Rook Authors. All rights reserved.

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

package kms

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"net"
	"testing"
	"time"

	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestInitKMIP(t *testing.T) {
	type args struct {
		config map[string]string
	}
	tests := []struct {
		name string
		args args
		want *kmipKMS
		err  error
	}{
		{
			name: "endpoint not set",
			args: args{
				config: map[string]string{},
			},
			want: nil,
			err:  ErrKMIPEndpointNotSet,
		},
		{
			name: "ca cert not set",
			args: args{
				config: map[string]string{
					kmipEndpoint: "pykimp.local",
				},
			},
			want: nil,
			err:  ErrKMIPCACertNotSet,
		},
		{
			name: "client cert not set",
			args: args{
				config: map[string]string{
					kmipEndpoint: "pykimp.local",
					KmipCACert:   "abcd",
				},
			},
			want: nil,
			err:  ErrKMIPClientCertNotSet,
		},
		{
			name: "client key not set",
			args: args{
				config: map[string]string{
					kmipEndpoint:   "pykimp.local",
					KmipCACert:     "abcd",
					KmipClientCert: "abcd",
				},
			},
			want: nil,
			err:  ErrKMIPClientKeyNotSet,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := InitKMIP(tt.args.config)
			assert.Equal(t, tt.err, err)
		})
	}
}

// newTestCertificate returns a PEM encoded self-signed CA certificate for 127.0.0.1 and its key.
func newTestCertificate(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "rook-kmip-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// TestKMIPClientCredentials checks that the client certificate, kept out of the connection
// details, is still the one the KMIP client presents to the server.
func TestKMIPClientCredentials(t *testing.T) {
	ctx := t.Context()
	ns := "rook-ceph"

	serverCertPEM, serverKeyPEM := newTestCertificate(t)
	clientCertPEM, clientKeyPEM := newTestCertificate(t)
	clientCertBlock, _ := pem.Decode(clientCertPEM)
	require.NotNil(t, clientCertBlock)

	// The server records the certificate each client presents during the TLS handshake and then
	// closes the connection, so the KMIP request that follows fails.
	serverCert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	require.NoError(t, err)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAnyClientCert,
	})
	require.NoError(t, err)
	defer listener.Close()
	peerCertificates := make(chan []byte, 2)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			tlsConn := conn.(*tls.Conn)
			var peerCertificate []byte
			if tlsConn.Handshake() == nil && len(tlsConn.ConnectionState().PeerCertificates) > 0 {
				peerCertificate = tlsConn.ConnectionState().PeerCertificates[0].Raw
			}
			peerCertificates <- peerCertificate
			conn.Close()
		}
	}()
	receivedCertificate := func() []byte {
		select {
		case peerCertificate := <-peerCertificates:
			return peerCertificate
		case <-time.After(10 * time.Second):
			return nil
		}
	}

	clusterdContext := &clusterd.Context{Clientset: test.New(t, 3)}
	tokenSecret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kmip-token", Namespace: ns},
		Data: map[string][]byte{
			KmipCACert:     serverCertPEM,
			KmipClientCert: clientCertPEM,
			KmipClientKey:  clientKeyPEM,
		},
	}
	_, err = clusterdContext.Clientset.CoreV1().Secrets(ns).Create(ctx, tokenSecret, metav1.CreateOptions{})
	require.NoError(t, err)
	// GetSecret looks up the key's KMIP unique identifier in this Secret before connecting
	uniqueIdentifierSecret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: GenerateOSDEncryptionSecretName("pvc"), Namespace: ns},
		Data:       map[string][]byte{OsdEncryptionSecretNameKeyName: []byte("unique-id")},
	}
	_, err = clusterdContext.Clientset.CoreV1().Secrets(ns).Create(ctx, uniqueIdentifierSecret, metav1.CreateOptions{})
	require.NoError(t, err)

	newConfig := func(tokenSecretName string) *Config {
		clusterSpec := &cephv1.ClusterSpec{Security: cephv1.ClusterSecuritySpec{KeyManagementService: cephv1.KeyManagementServiceSpec{
			ConnectionDetails: map[string]string{
				Provider:     TypeKMIP,
				kmipEndpoint: listener.Addr().String(),
			},
			TokenSecretName: tokenSecretName,
		}}}
		return NewConfig(clusterdContext, clusterSpec, &cephclient.ClusterInfo{Namespace: ns, Context: ctx})
	}

	t.Run("client certificate read from the token Secret", func(t *testing.T) {
		c := newConfig("kmip-token")
		connectionDetails := maps.Clone(c.clusterSpec.Security.KeyManagementService.ConnectionDetails)

		_, err := c.GetSecret("pvc")
		assert.ErrorContains(t, err, "failed to connect to kmip kms")
		assert.Equal(t, clientCertBlock.Bytes, receivedCertificate())
		assert.Equal(t, connectionDetails, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
	})

	t.Run("client certificate set on the config", func(t *testing.T) {
		c := newConfig("")
		c.Credentials = map[string]string{
			KmipCACert:     string(serverCertPEM),
			KmipClientCert: string(clientCertPEM),
			KmipClientKey:  string(clientKeyPEM),
		}
		connectionDetails := maps.Clone(c.clusterSpec.Security.KeyManagementService.ConnectionDetails)

		_, err := c.GetSecret("pvc")
		assert.ErrorContains(t, err, "failed to connect to kmip kms")
		assert.Equal(t, clientCertBlock.Bytes, receivedCertificate())
		assert.Equal(t, connectionDetails, c.clusterSpec.Security.KeyManagementService.ConnectionDetails)
	})
}
