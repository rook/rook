/*
Copyright 2020 The Kubernetes Authors.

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

package bucket

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/ceph/go-ceph/rgw/admin"
	bktv1alpha1 "github.com/kube-object-storage/lib-bucket-provisioner/pkg/apis/objectbucket.io/v1alpha1"
	apibkt "github.com/kube-object-storage/lib-bucket-provisioner/pkg/provisioner/api"
	cephv1 "github.com/rook/rook/pkg/apis/ceph.rook.io/v1"
	rookclient "github.com/rook/rook/pkg/client/clientset/versioned/fake"
	"github.com/rook/rook/pkg/clusterd"
	"github.com/rook/rook/pkg/daemon/ceph/client"
	opcontroller "github.com/rook/rook/pkg/operator/ceph/controller"
	"github.com/rook/rook/pkg/operator/ceph/object"
	"github.com/rook/rook/pkg/operator/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	userPath   = "rgw.test/admin/user"
	bucketPath = "rgw.test/admin/bucket"
)

func TestPopulateDomainAndPort(t *testing.T) {
	ctx := t.Context()
	store := "test-store"
	namespace := "ns"
	clusterInfo := client.AdminTestClusterInfo(namespace)
	p := NewProvisioner(&clusterd.Context{RookClientset: rookclient.NewSimpleClientset(), Clientset: test.New(t, 1)}, clusterInfo)
	p.objectContext = object.NewContext(p.context, clusterInfo, store)
	sc := &storagev1.StorageClass{
		Parameters: map[string]string{
			"foo": "bar",
		},
	}

	// No endpoint and no CephObjectStore
	err := p.populateDomainAndPort(sc)
	assert.Error(t, err)

	// Endpoint is set but port is missing
	sc.Parameters["endpoint"] = "192.168.0.1"
	err = p.populateDomainAndPort(sc)
	assert.Error(t, err)

	// Endpoint is set but IP is missing
	sc.Parameters["endpoint"] = ":80"
	err = p.populateDomainAndPort(sc)
	assert.Error(t, err)

	// Endpoint is correct
	sc.Parameters["endpoint"] = "192.168.0.1:80"
	err = p.populateDomainAndPort(sc)
	assert.NoError(t, err)
	assert.Equal(t, "192.168.0.1", p.storeDomainName)
	assert.Equal(t, int32(80), p.storePort)

	// No endpoint but a CephObjectStore
	sc.Parameters["endpoint"] = ""
	sc.Parameters["objectStoreNamespace"] = namespace
	sc.Parameters["objectStoreName"] = store
	cephObjectStore := &cephv1.CephObjectStore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      store,
			Namespace: namespace,
		},
		TypeMeta: metav1.TypeMeta{
			Kind: "CephObjectStore",
		},
		Spec: cephv1.ObjectStoreSpec{
			Gateway: cephv1.GatewaySpec{
				Port: int32(80),
			},
		},
	}
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", object.AppName, store),
			Namespace: namespace,
		},
		Spec: v1.ServiceSpec{
			ClusterIP: "192.168.0.1",
			Ports:     []v1.ServicePort{{Name: "port", Port: int32(80)}},
		},
	}

	_, err = p.context.RookClientset.CephV1().CephObjectStores(namespace).Create(ctx, cephObjectStore, metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = p.context.Clientset.CoreV1().Services(namespace).Create(ctx, svc, metav1.CreateOptions{})
	assert.NoError(t, err)
	p.objectStoreName = store
	err = p.populateDomainAndPort(sc)
	assert.NoError(t, err)
	assert.Equal(t, "rook-ceph-rgw-test-store.ns.svc", p.storeDomainName)
}

func TestQuanityToInt64(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    *int64
		wantErr bool
	}{
		{"foo is invalid", "foo", nil, true},
		{"2gb size is invalid", "2g", nil, true},
		{"2G size is valid", "2G", &(&struct{ i int64 }{2000000000}).i, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := quanityToInt64(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("quanityToInt64() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != nil && tt.want != nil && *got != *tt.want {
				t.Errorf("quanityToInt64() = %v, want %v", *got, *tt.want)
			} else if got != nil && tt.want == nil {
				t.Errorf("quanityToInt64() = %v, want %v", *got, tt.want)
			} else if got == nil && tt.want != nil {
				t.Errorf("quanityToInt64() = %v, want %v", got, *tt.want)
			}
		})
	}
}

func TestProvisioner_setUserQuota(t *testing.T) {
	newProvisioner := func(t *testing.T, getResult *map[string]string, getSeen, putSeen *map[string][]string) *Provisioner {
		mockClient := &object.MockClient{
			MockDo: func(req *http.Request) (*http.Response, error) {
				path := req.URL.Path

				// t.Logf("HTTP req: %#v", req)
				t.Logf("HTTP %s: %s %s", req.Method, path, req.URL.RawQuery)

				statusCode := 200
				if _, ok := (*getResult)[path]; !ok {
					// path not configured
					statusCode = 500
				}
				responseBody := []byte(`[]`)

				switch method := req.Method; method {
				case http.MethodGet:
					(*getSeen)[path] = append((*getSeen)[path], req.URL.RawQuery)
					responseBody = []byte((*getResult)[path])
				case http.MethodPut:
					if (*putSeen)[path] == nil {
						(*putSeen)[path] = []string{}
					}
					(*putSeen)[path] = append((*putSeen)[path], req.URL.RawQuery)
				default:
					panic(fmt.Sprintf("unexpected request: %q. method %q. path %q", req.URL.RawQuery, req.Method, path))
				}

				return &http.Response{
					StatusCode: statusCode,
					Body:       io.NopCloser(bytes.NewReader(responseBody)),
				}, nil
			},
		}

		adminClient, err := admin.New("rgw.test", "accesskey", "secretkey", mockClient)
		assert.NoError(t, err)

		clusterInfo := &client.ClusterInfo{
			Context: context.Background(),
		}
		p := &Provisioner{
			clusterInfo:    clusterInfo,
			cephUserName:   "bob",
			adminOpsClient: adminClient,
			objectContext:  object.NewContext(&clusterd.Context{}, clusterInfo, "store"),
		}

		return p
	}

	t.Run("user quota should remain disabled", func(t *testing.T) {
		getResult := map[string]string{
			userPath: `{"enabled":false,"check_on_raw":false,"max_size":-1024,"max_size_kb":0,"max_objects":-1}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{}}
		err := p.setUserQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("uid=bob", getSeen[userPath]), 1)

		assert.Len(t, putSeen[userPath], 0) // user quota should not be touched
	})

	t.Run("user quota should be disabled", func(t *testing.T) {
		getResult := map[string]string{
			userPath: `{"enabled":true,"check_on_raw":false,"max_size":-1024,"max_size_kb":0,"max_objects":2}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{}}
		err := p.setUserQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("uid=bob", getSeen[userPath]), 1)

		assert.Len(t, putSeen[userPath], 1)
		assert.Equal(t, 1, numberOfCallsWithValue("enabled=false", putSeen[userPath]))
	})

	t.Run("user maxSize quota should be enabled", func(t *testing.T) {
		getResult := map[string]string{
			userPath: `{"enabled":false,"check_on_raw":false,"max_size":-1024,"max_size_kb":0,"max_objects":-1}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{
			maxSize: aws.Int64(2),
		}}
		err := p.setUserQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("uid=bob", getSeen[userPath]), 1)

		assert.Len(t, putSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("enabled=true", putSeen[userPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-size=2", putSeen[userPath]), 1)
	})

	t.Run("user maxObjects quota should be enabled", func(t *testing.T) {
		getResult := map[string]string{
			userPath: `{"enabled":false,"check_on_raw":false,"max_size":-1024,"max_size_kb":0,"max_objects":-1}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{
			maxObjects: aws.Int64(2),
		}}
		err := p.setUserQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("uid=bob", getSeen[userPath]), 1)

		assert.Len(t, putSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("enabled=true", putSeen[userPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-objects=2", putSeen[userPath]), 1)
	})

	t.Run("user maxObjects and maxSize quotas should be enabled", func(t *testing.T) {
		getResult := map[string]string{
			userPath: `{"enabled":false,"check_on_raw":false,"max_size":-1024,"max_size_kb":0,"max_objects":-1}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{
			maxObjects: aws.Int64(2),
			maxSize:    aws.Int64(3),
		}}
		err := p.setUserQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("uid=bob", getSeen[userPath]), 1)

		assert.Len(t, putSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("enabled=true", putSeen[userPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-objects=2", putSeen[userPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-size=3", putSeen[userPath]), 1)
	})

	t.Run("user quotas are enabled and need updated enabled", func(t *testing.T) {
		getResult := map[string]string{
			userPath: `{"enabled":true,"check_on_raw":false,"max_size":1,"max_size_kb":0,"max_objects":1}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{
			maxObjects: aws.Int64(12),
			maxSize:    aws.Int64(13),
		}}
		err := p.setUserQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("uid=bob", getSeen[userPath]), 1)

		assert.Len(t, putSeen[userPath], 1)
		assert.Equal(t, numberOfCallsWithValue("enabled=true", putSeen[userPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-objects=12", putSeen[userPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-size=13", putSeen[userPath]), 1)
	})
}

func TestProvisioner_setBucketQuota(t *testing.T) {
	newProvisioner := func(t *testing.T, getResult *map[string]string, getSeen, putSeen *map[string][]string) *Provisioner {
		mockClient := &object.MockClient{
			MockDo: func(req *http.Request) (*http.Response, error) {
				path := req.URL.Path

				// t.Logf("HTTP req: %#v", req)
				t.Logf("HTTP %s: %s %s", req.Method, path, req.URL.RawQuery)

				statusCode := 200
				if _, ok := (*getResult)[path]; !ok {
					// path not configured
					statusCode = 500
				}
				responseBody := []byte(`[]`)

				switch method := req.Method; method {
				case http.MethodGet:
					(*getSeen)[path] = append((*getSeen)[path], req.URL.RawQuery)
					responseBody = []byte((*getResult)[path])
				case http.MethodPut:
					if (*putSeen)[path] == nil {
						(*putSeen)[path] = []string{}
					}
					(*putSeen)[path] = append((*putSeen)[path], req.URL.RawQuery)
				default:
					panic(fmt.Sprintf("unexpected request: %q. method %q. path %q", req.URL.RawQuery, req.Method, path))
				}

				return &http.Response{
					StatusCode: statusCode,
					Body:       io.NopCloser(bytes.NewReader(responseBody)),
				}, nil
			},
		}

		adminClient, err := admin.New("rgw.test", "accesskey", "secretkey", mockClient)
		assert.NoError(t, err)

		clusterInfo := &client.ClusterInfo{
			Context: context.Background(),
		}
		p := &Provisioner{
			clusterInfo:    clusterInfo,
			cephUserName:   "bob",
			adminOpsClient: adminClient,
			objectContext:  object.NewContext(&clusterd.Context{}, clusterInfo, "store"),
		}

		return p
	}

	t.Run("bucket quota should remain disabled", func(t *testing.T) {
		getResult := map[string]string{
			bucketPath: `{"bucket_quota":{"enabled":false,"check_on_raw":false,"max_size":-1024,"max_size_kb":0,"max_objects":-1}}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{}}
		err := p.setBucketQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[bucketPath], 1)
		assert.Equal(t, numberOfCallsWithValue("bucket=bob", getSeen[bucketPath]), 1)

		assert.Len(t, putSeen[bucketPath], 0) // bucket quota should not be touched
	})

	t.Run("bucket quota should be disabled", func(t *testing.T) {
		getResult := map[string]string{
			bucketPath: `{"owner": "bob","bucket_quota":{"enabled":true,"check_on_raw":false,"max_size":-1024,"max_size_kb":0,"max_objects":3}}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{}}
		err := p.setBucketQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[bucketPath], 1)
		assert.Equal(t, numberOfCallsWithValue("bucket=bob", getSeen[bucketPath]), 1)

		assert.Len(t, putSeen[bucketPath], 1)
		assert.Equal(t, 1, numberOfCallsWithValue("enabled=false", putSeen[bucketPath]))
	})

	t.Run("bucket maxObjects quota should be enabled", func(t *testing.T) {
		getResult := map[string]string{
			bucketPath: `{"bucket_quota":{"enabled":false,"check_on_raw":false,"max_size":-1,"max_size_kb":0,"max_objects":-1}}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{
			bucketMaxObjects: aws.Int64(4),
		}}
		err := p.setBucketQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[bucketPath], 1)
		assert.Equal(t, numberOfCallsWithValue("bucket=bob", getSeen[bucketPath]), 1)

		assert.Len(t, putSeen[bucketPath], 1)
		assert.Equal(t, numberOfCallsWithValue("enabled=true", putSeen[bucketPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-objects=4", putSeen[bucketPath]), 1)
	})

	t.Run("bucket maxSize quota should be enabled", func(t *testing.T) {
		getResult := map[string]string{
			bucketPath: `{"bucket_quota":{"enabled":false,"check_on_raw":false,"max_size":-1024,"max_size_kb":0,"max_objects":-1}}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{
			bucketMaxSize: aws.Int64(5),
		}}
		err := p.setBucketQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[bucketPath], 1)
		assert.Equal(t, numberOfCallsWithValue("bucket=bob", getSeen[bucketPath]), 1)

		assert.Len(t, putSeen[bucketPath], 1)
		assert.Equal(t, numberOfCallsWithValue("enabled=true", putSeen[bucketPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-size=5", putSeen[bucketPath]), 1)
	})

	t.Run("bucket quotas are enabled and need updated enabled", func(t *testing.T) {
		getResult := map[string]string{
			bucketPath: `{"bucket_quota":{"enabled":true,"check_on_raw":false,"max_size":5,"max_size_kb":0,"max_objects":4}}`,
		}
		getSeen := map[string][]string{}
		putSeen := map[string][]string{}

		p := newProvisioner(t, &getResult, &getSeen, &putSeen)
		p.setBucketName("bob")

		bucket := &bucket{additionalConfig: &additionalConfigSpec{
			bucketMaxObjects: aws.Int64(14),
			bucketMaxSize:    aws.Int64(15),
		}}
		err := p.setBucketQuota(bucket)
		assert.NoError(t, err)

		assert.Len(t, getSeen[bucketPath], 1)
		assert.Equal(t, numberOfCallsWithValue("bucket=bob", getSeen[bucketPath]), 1)

		assert.Len(t, putSeen[bucketPath], 1)
		assert.Equal(t, numberOfCallsWithValue("enabled=true", putSeen[bucketPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-objects=14", putSeen[bucketPath]), 1)
		assert.Equal(t, numberOfCallsWithValue("max-size=15", putSeen[bucketPath]), 1)
	})
}

func TestProvisioner_additionalConfigSpecFromMap(t *testing.T) {
	t.Run("does not fail on empty map", func(t *testing.T) {
		spec, err := additionalConfigSpecFromMap(map[string]string{})
		assert.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{}, *spec)
	})

	t.Run("maxObjects field should be set", func(t *testing.T) {
		opcontroller.SetObcAllowAdditionalConfigFields()

		spec, err := additionalConfigSpecFromMap(map[string]string{"maxObjects": "2"})
		assert.NoError(t, err)
		var i int64 = 2
		assert.Equal(t, additionalConfigSpec{maxObjects: &i}, *spec)
	})

	t.Run("maxSize field should be set", func(t *testing.T) {
		opcontroller.SetObcAllowAdditionalConfigFields()

		spec, err := additionalConfigSpecFromMap(map[string]string{"maxSize": "3"})
		assert.NoError(t, err)
		var i int64 = 3
		assert.Equal(t, additionalConfigSpec{maxSize: &i}, *spec)
	})

	t.Run("bucketMaxObjects field should be set", func(t *testing.T) {
		os.Setenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS", "bucketMaxObjects")
		defer os.Unsetenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS")
		opcontroller.SetObcAllowAdditionalConfigFields()
		defer opcontroller.SetObcAllowAdditionalConfigFields()

		spec, err := additionalConfigSpecFromMap(map[string]string{"bucketMaxObjects": "4"})
		assert.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{bucketMaxObjects: &(&struct{ i int64 }{4}).i}, *spec)
	})

	t.Run("bucketMaxSize field should be set", func(t *testing.T) {
		os.Setenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS", "bucketMaxSize")
		defer os.Unsetenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS")
		opcontroller.SetObcAllowAdditionalConfigFields()
		defer opcontroller.SetObcAllowAdditionalConfigFields()

		spec, err := additionalConfigSpecFromMap(map[string]string{"bucketMaxSize": "5"})
		assert.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{bucketMaxSize: &(&struct{ i int64 }{5}).i}, *spec)
	})

	t.Run("bucketPolicy field should be set", func(t *testing.T) {
		os.Setenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS", "bucketPolicy")
		defer os.Unsetenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS")
		opcontroller.SetObcAllowAdditionalConfigFields()
		defer opcontroller.SetObcAllowAdditionalConfigFields()

		spec, err := additionalConfigSpecFromMap(map[string]string{"bucketPolicy": "foo"})
		assert.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{bucketPolicy: &(&struct{ s string }{"foo"}).s}, *spec)
	})

	t.Run("bucketLifecycle field should be set", func(t *testing.T) {
		os.Setenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS", "bucketLifecycle")
		defer os.Unsetenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS")
		opcontroller.SetObcAllowAdditionalConfigFields()
		defer opcontroller.SetObcAllowAdditionalConfigFields()

		spec, err := additionalConfigSpecFromMap(map[string]string{"bucketLifecycle": "foo"})
		assert.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{bucketLifecycle: &(&struct{ s string }{"foo"}).s}, *spec)
	})

	t.Run("bucketOwner field should be set", func(t *testing.T) {
		os.Setenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS", "bucketOwner")
		defer os.Unsetenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS")
		opcontroller.SetObcAllowAdditionalConfigFields()
		defer opcontroller.SetObcAllowAdditionalConfigFields()

		spec, err := additionalConfigSpecFromMap(map[string]string{"bucketOwner": "foo"})
		assert.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{bucketOwner: &(&struct{ s string }{"foo"}).s}, *spec)
	})

	t.Run("bucketTags field should be set", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")

		spec, err := additionalConfigSpecFromMap(map[string]string{"bucketTags": `{"team":"storage","empty":""}`})
		require.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{bucketTags: map[string]string{"team": "storage", "empty": ""}}, *spec)
	})

	t.Run("bucketTags must be a valid tag set", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")

		tooMany := map[string]string{}
		for i := range maxBucketTags + 1 {
			tooMany[fmt.Sprintf("k%d", i)] = "v"
		}
		tooManyJSON, err := json.Marshal(tooMany)
		require.NoError(t, err)

		for name, raw := range map[string]string{
			"not JSON":         `team=storage`,
			"null":             `null`,
			"not an object":    `["team"]`,
			"non-string value": `{"count":1}`,
			"too many tags":    string(tooManyJSON),
			"empty key":        `{"":"v"}`,
			"key too long":     fmt.Sprintf(`{%q:"v"}`, strings.Repeat("k", maxBucketTagKeySize+1)),
			"value too long":   fmt.Sprintf(`{"k":%q}`, strings.Repeat("v", maxBucketTagValSize+1)),
		} {
			_, err := additionalConfigSpecFromMap(map[string]string{"bucketTags": raw})
			assert.Error(t, err, name)
		}
	})

	t.Run("bucketTags at the limits is accepted", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")

		tags := map[string]string{strings.Repeat("k", maxBucketTagKeySize): strings.Repeat("v", maxBucketTagValSize)}
		for i := range maxBucketTags - 1 {
			tags[fmt.Sprintf("k%d", i)] = "v"
		}
		raw, err := json.Marshal(tags)
		require.NoError(t, err)

		spec, err := additionalConfigSpecFromMap(map[string]string{"bucketTags": string(raw)})
		require.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{bucketTags: tags}, *spec)
	})

	t.Run("fields disallowed by default", func(t *testing.T) {
		opcontroller.SetObcAllowAdditionalConfigFields()

		for _, configKey := range []string{"bucketMaxObjects", "bucketMaxSize", "bucketPolicy", "bucketLifecycle", "bucketOwner", "bucketTags"} {
			_, err := additionalConfigSpecFromMap(map[string]string{configKey: "foo"})
			assert.Error(t, err)
		}
	})

	t.Run("does not fail on empty map", func(t *testing.T) {
		opcontroller.SetObcAllowAdditionalConfigFields()

		spec, err := additionalConfigSpecFromMap(map[string]string{})
		assert.NoError(t, err)
		assert.Equal(t, additionalConfigSpec{}, *spec)
	})
}

// allowObcConfigFields sets the OBC additionalConfig allowlist for the duration of a test.
func allowObcConfigFields(t *testing.T, fields string) {
	t.Helper()
	// registered before t.Setenv so that it runs after the environment is restored
	t.Cleanup(opcontroller.SetObcAllowAdditionalConfigFields)
	t.Setenv("ROOK_OBC_ALLOW_ADDITIONAL_CONFIG_FIELDS", fields)
	opcontroller.SetObcAllowAdditionalConfigFields()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// fakeTaggingS3 serves the S3 bucket tagging API for one bucket and records each request.
type fakeTaggingS3 struct {
	// liveTagSet is the TagSet XML returned by GET; nil means the bucket has no tags
	liveTagSet *string
	// getStatus overrides the GET response with an error of this status
	getStatus int
	requests  []string
	putBody   string
}

func (f *fakeTaggingS3) roundTrip(req *http.Request) (*http.Response, error) {
	f.requests = append(f.requests, req.Method+" "+req.URL.Path)
	if _, ok := req.URL.Query()["tagging"]; !ok {
		return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
	}

	status, body := http.StatusOK, ""
	switch req.Method {
	case http.MethodGet:
		switch {
		case f.getStatus != 0:
			status, body = f.getStatus, `<Error><Code>AccessDenied</Code></Error>`
		case f.liveTagSet == nil:
			status, body = http.StatusNotFound, `<Error><Code>NoSuchTagSet</Code></Error>`
		default:
			body = `<Tagging><TagSet>` + *f.liveTagSet + `</TagSet></Tagging>`
		}
	case http.MethodPut:
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		f.putBody = string(b)
	case http.MethodDelete:
		status = http.StatusNoContent
	default:
		return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL)
	}

	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/xml"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func TestProvisioner_setBucketTags(t *testing.T) {
	newProvisioner := func(t *testing.T, fake *fakeTaggingS3) *Provisioner {
		t.Helper()
		s3Agent, err := object.NewS3Agent("accesskey", "secretkey", "http://rgw.test", false, nil, false,
			&http.Client{Transport: roundTripFunc(fake.roundTrip)})
		require.NoError(t, err)

		clusterInfo := &client.ClusterInfo{Context: context.Background()}
		return &Provisioner{
			clusterInfo:   clusterInfo,
			bucketName:    "bob",
			s3Agent:       s3Agent,
			objectContext: object.NewContext(&clusterd.Context{}, clusterInfo, "store"),
		}
	}
	t.Run("tags are not managed unless bucketTags is allowed", func(t *testing.T) {
		opcontroller.SetObcAllowAdditionalConfigFields()
		fake := &fakeTaggingS3{liveTagSet: new(`<Tag><Key>team</Key><Value>storage</Value></Tag>`)}

		err := newProvisioner(t, fake).setBucketTags(&bucket{additionalConfig: &additionalConfigSpec{}})
		assert.NoError(t, err)
		assert.Empty(t, fake.requests)
	})

	t.Run("untagged bucket stays untagged", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")
		fake := &fakeTaggingS3{}

		err := newProvisioner(t, fake).setBucketTags(&bucket{additionalConfig: &additionalConfigSpec{}})
		assert.NoError(t, err)
		assert.Equal(t, []string{"GET /bob"}, fake.requests)
	})

	t.Run("untagged bucket is tagged in key order", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")
		fake := &fakeTaggingS3{}

		err := newProvisioner(t, fake).setBucketTags(&bucket{additionalConfig: &additionalConfigSpec{
			bucketTags: map[string]string{"team": "storage", "app": "photos"},
		}})
		assert.NoError(t, err)
		assert.Equal(t, []string{"GET /bob", "PUT /bob"}, fake.requests)
		assert.Contains(t, fake.putBody,
			`<TagSet><Tag><Key>app</Key><Value>photos</Value></Tag><Tag><Key>team</Key><Value>storage</Value></Tag></TagSet>`)
	})

	t.Run("matching tags are not rewritten", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")
		fake := &fakeTaggingS3{liveTagSet: new(
			`<Tag><Key>team</Key><Value>storage</Value></Tag><Tag><Key>app</Key><Value>photos</Value></Tag>`)}

		err := newProvisioner(t, fake).setBucketTags(&bucket{additionalConfig: &additionalConfigSpec{
			bucketTags: map[string]string{"app": "photos", "team": "storage"},
		}})
		assert.NoError(t, err)
		assert.Equal(t, []string{"GET /bob"}, fake.requests)
	})

	t.Run("changed tags replace the live tag set", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")
		fake := &fakeTaggingS3{liveTagSet: new(
			`<Tag><Key>team</Key><Value>storage</Value></Tag><Tag><Key>stale</Key><Value>x</Value></Tag>`)}

		err := newProvisioner(t, fake).setBucketTags(&bucket{additionalConfig: &additionalConfigSpec{
			bucketTags: map[string]string{"team": "object"},
		}})
		assert.NoError(t, err)
		assert.Equal(t, []string{"GET /bob", "PUT /bob"}, fake.requests)
		assert.Contains(t, fake.putBody, `<TagSet><Tag><Key>team</Key><Value>object</Value></Tag></TagSet>`)
	})

	t.Run("absent bucketTags removes live tags", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")
		fake := &fakeTaggingS3{liveTagSet: new(`<Tag><Key>team</Key><Value>storage</Value></Tag>`)}

		err := newProvisioner(t, fake).setBucketTags(&bucket{additionalConfig: &additionalConfigSpec{}})
		assert.NoError(t, err)
		assert.Equal(t, []string{"GET /bob", "DELETE /bob"}, fake.requests)
	})

	t.Run("empty bucketTags removes live tags", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")
		fake := &fakeTaggingS3{liveTagSet: new(`<Tag><Key>team</Key><Value>storage</Value></Tag>`)}

		err := newProvisioner(t, fake).setBucketTags(&bucket{additionalConfig: &additionalConfigSpec{
			bucketTags: map[string]string{},
		}})
		assert.NoError(t, err)
		assert.Equal(t, []string{"GET /bob", "DELETE /bob"}, fake.requests)
	})

	t.Run("failure to read live tags is an error", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")
		fake := &fakeTaggingS3{getStatus: http.StatusForbidden}

		err := newProvisioner(t, fake).setBucketTags(&bucket{additionalConfig: &additionalConfigSpec{
			bucketTags: map[string]string{"team": "storage"},
		}})
		assert.Error(t, err)
		assert.Equal(t, []string{"GET /bob"}, fake.requests)
	})

	t.Run("granted bucket tags are never written", func(t *testing.T) {
		allowObcConfigFields(t, "bucketTags")
		fake := &fakeTaggingS3{liveTagSet: new(`<Tag><Key>team</Key><Value>storage</Value></Tag>`)}

		for _, tags := range []map[string]string{nil, {"team": "object"}} {
			err := newProvisioner(t, fake).setBucketTags(&bucket{granted: true, additionalConfig: &additionalConfigSpec{bucketTags: tags}})
			assert.NoError(t, err)
		}
		assert.Empty(t, fake.requests)
	})
}

func TestProvisioner_GrantRefusesBucketTags(t *testing.T) {
	allowObcConfigFields(t, "bucketTags")
	clusterInfo := &client.ClusterInfo{Context: context.Background()}
	p := Provisioner{
		clusterInfo:   clusterInfo,
		objectContext: object.NewContext(&clusterd.Context{}, clusterInfo, "store"),
	}

	// nothing else is set up, so getting past the refusal panics
	var ob *bktv1alpha1.ObjectBucket
	var err error
	require.NotPanics(t, func() {
		ob, err = p.Grant(&apibkt.BucketOptions{
			BucketName: "shared",
			ObjectBucketClaim: &bktv1alpha1.ObjectBucketClaim{
				Spec: bktv1alpha1.ObjectBucketClaimSpec{AdditionalConfig: map[string]string{"bucketTags": `{"team":"storage"}`}},
			},
		})
	})
	assert.ErrorContains(t, err, "bucketTags cannot be set")
	assert.Nil(t, ob)
}

func numberOfCallsWithValue(substr string, strs []string) int {
	count := 0
	for _, s := range strs {
		if strings.Contains(s, substr) {
			count++
		}
	}
	return count
}
