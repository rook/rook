/*
Copyright 2026 The Rook Authors. All rights reserved.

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

package leakguard

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The example token from betterleaks' examples/simple.go, split so that secret
// scanners reading this source do not flag it.
const githubToken = "ghp_" + "aB3dE5fG7hI9jK1mN3pQ5rS7tU9vW1xY3zA5"

// asaasToken matches asaas-api-token, whose leading context
// (?:^|[^A-Za-z0-9_-]) can match the newline ending the previous line.
const asaasToken = "$aact_" + "prod_" + "aB3dE5fG7hI9jK1mN3pQ5rS7tU9vW1xY"

// fakeCephxKey returns a key in the encoding of Ceph's CryptoKey: a
// little-endian uint16 type, an 8-byte creation time, a little-endian uint16
// secret length, then the secret, all standard base64 encoded. The creation
// time is seed and the secret is a hash of what precedes it, so each
// (keyType, seed) yields the same key on every run.
func fakeCephxKey(t *testing.T, keyType uint16, seed uint64) string {
	t.Helper()
	var secretLen uint16
	switch keyType {
	case 1:
		secretLen = 16
	case 2:
		secretLen = 32
	default:
		t.Fatalf("unknown cephx key type %d", keyType)
	}

	buf := binary.LittleEndian.AppendUint16(nil, keyType)
	buf = binary.LittleEndian.AppendUint64(buf, seed)
	secret := sha256.Sum256(buf)
	buf = binary.LittleEndian.AppendUint16(buf, secretLen)
	buf = append(buf, secret[:secretLen]...)
	return base64.StdEncoding.EncodeToString(buf)
}

// fakeKey returns n characters of alphabet, n at most 64. Each seed yields
// the same key on every run.
func fakeKey(seed byte, alphabet string, n int) string {
	sum := sha512.Sum512([]byte{seed})
	key := make([]byte, n)
	for i := range key {
		key[i] = alphabet[int(sum[i])%len(alphabet)]
	}
	return string(key)
}

// fakeS3SecretKey returns a secret key in the shape Ceph generates: 40
// characters of [A-Za-z0-9].
func fakeS3SecretKey(seed byte) string {
	return fakeKey(seed, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 40)
}

// fakeS3AccessKey returns an access key ID in the shape Ceph generates: 20
// characters of [A-Z0-9].
func fakeS3AccessKey(seed byte) string {
	return fakeKey(seed, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 20)
}

// fakeRealmSecretKey returns a key in the shape Rook generates for a realm:
// 28 bytes, unpadded base64url encoded to 38 characters of [A-Za-z0-9_-].
// Bytes 12 and 13 encode the characters "-_", the two the encoding adds to
// [A-Za-z0-9]. Each seed yields the same key on every run.
func fakeRealmSecretKey(seed byte) string {
	sum := sha256.Sum256([]byte{seed})
	raw := sum[:28]
	raw[12], raw[13] = 0xfb, 0xff
	return base64.RawURLEncoding.EncodeToString(raw)
}

// fakeRealmAccessKey returns an access key ID in the shape Rook generates for
// a realm: 14 bytes, unpadded base64url encoded to 19 characters.
func fakeRealmAccessKey(seed byte) string {
	sum := sha256.Sum256([]byte{seed})
	return base64.RawURLEncoding.EncodeToString(sum[:14])
}

// fakeUID returns a UID in the shape of a Kubernetes object's.
func fakeUID(seed byte) string {
	sum := sha256.Sum256([]byte{seed})
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

const (
	s3SecretKeyRule = "rook-s3-secret-key" //nolint:gosec // a rule ID, not a credential
	// rgwAccessLogPrefix and radosgwAdminPrefix begin an RGW beast access log
	// line and a Rook operator line logging a radosgw-admin command.
	rgwAccessLogPrefix = `debug 2026-11-21T20:32:42.771+0000 7f0000000000  1 beast: 0x7f0000000000: 10.244.0.6 - rgw-admin-ops-user [21/Nov/2026:20:32:42.766 +0000] `
	radosgwAdminPrefix = `2026-11-21 15:59:24.111082 D | exec: Running command: radosgw-admin user create --uid=user1 --display-name=user1 `
)

func newBetterleaks(t *testing.T) Detector {
	t.Helper()
	d, err := NewBetterleaks()
	require.NoError(t, err)
	return d
}

// ruleSecrets returns the secret of each match of rule in content, which
// findings never carry.
func ruleSecrets(t *testing.T, rule, content string) []string {
	t.Helper()
	var secrets []string
	for _, r := range newBetterleaks(t).(*betterleaks).scanner.ScanString(content) {
		if r.RuleID == rule {
			secrets = append(secrets, r.Match.Value)
		}
	}
	return secrets
}

func ruleIDs(findings []Finding) []string {
	ids := make([]string, 0, len(findings))
	for _, f := range findings {
		ids = append(ids, f.What)
	}
	return ids
}

func TestFakeS3KeyShape(t *testing.T) {
	assert.Regexp(t, `^[A-Za-z0-9]{40}$`, fakeS3SecretKey(1))
	assert.NotEqual(t, fakeS3SecretKey(1), fakeS3SecretKey(2))
	assert.Regexp(t, `^[A-Z0-9]{20}$`, fakeS3AccessKey(1))
	assert.Regexp(t, `^[A-Za-z0-9_-]{19}$`, fakeRealmAccessKey(1))

	realm := fakeRealmSecretKey(1)
	assert.Regexp(t, `^[A-Za-z0-9_-]{38}$`, realm)
	assert.Contains(t, realm, "-_")
}

func TestFakeUIDShape(t *testing.T) {
	assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, fakeUID(1))
}

func TestFakeCephxKeyShape(t *testing.T) {
	aes := fakeCephxKey(t, 1, 1)
	assert.Len(t, aes, 40)
	assert.True(t, strings.HasPrefix(aes, "AQ"))
	assert.True(t, strings.HasSuffix(aes, "=="))

	aes256k := fakeCephxKey(t, 2, 1)
	assert.Len(t, aes256k, 60)
	assert.True(t, strings.HasPrefix(aes256k, "Ag"))
	assert.True(t, strings.HasSuffix(aes256k, "="))
	assert.False(t, strings.HasSuffix(aes256k, "=="))
}

func TestBetterleaksFindsCephxKey(t *testing.T) {
	path, rel := writeLog(t, strings.Join([]string{
		"starting",
		"key = " + fakeCephxKey(t, 1, 1),
		"loading keyring",
		"[client.admin]\n\tkey = " + fakeCephxKey(t, 2, 2),
		"done",
	}, "\n")+"\n")

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "rook-cephx-key", Location: Location{File: rel, Line: 2}},
		{Detector: d.Name(), What: "rook-cephx-key", Location: Location{File: rel, Line: 5}},
	}, findings)
}

func TestBetterleaksFindsDefaultRule(t *testing.T) {
	path, rel := writeLog(t, "starting\nGITHUB_TOKEN="+githubToken+"\ndone\n")

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "github-pat", Location: Location{File: rel, Line: 2}},
	}, findings)
}

func TestBetterleaksIgnoresCleanLog(t *testing.T) {
	path, rel := writeLog(t, "starting\nloading keyring\ndone\n")

	findings, err := newBetterleaks(t).ScanFile(path, rel)
	require.NoError(t, err)
	assert.Empty(t, findings)
}

func TestBetterleaksReportsEachRuleOncePerLine(t *testing.T) {
	path, rel := writeLog(t, fakeCephxKey(t, 1, 1)+" "+fakeCephxKey(t, 1, 2)+"\n")

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "rook-cephx-key", Location: Location{File: rel, Line: 1}},
	}, findings)
}

func TestBetterleaksLongLine(t *testing.T) {
	path, rel := writeLog(t, strings.Repeat("x ", 1<<19)+fakeCephxKey(t, 1, 1)+" tail")

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "rook-cephx-key", Location: Location{File: rel, Line: 1}},
	}, findings)
}

func TestBetterleaksReportsEachLineOfARepeatedMatch(t *testing.T) {
	key := fakeCephxKey(t, 1, 1)
	path, rel := writeLog(t, "key = "+key+"\nstarting\nkey = "+key+"\n")

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "rook-cephx-key", Location: Location{File: rel, Line: 1}},
		{Detector: d.Name(), What: "rook-cephx-key", Location: Location{File: rel, Line: 3}},
	}, findings)
}

func TestBetterleaksMatchAtLineStart(t *testing.T) {
	path, rel := writeLog(t, "first line here\n"+asaasToken+"\nthird\n")

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "asaas-api-token", Location: Location{File: rel, Line: 2}},
	}, findings)
}

// The padding line after the token ends the first chunk betterleaksOverlap-1
// bytes later, so the token's line is the first line scanned again.
func TestBetterleaksMatchAtLineStartOfOverlap(t *testing.T) {
	tokenLine := asaasToken + "\n"
	padding := strings.Repeat("x", betterleaksOverlap-2) + "\n"
	var b strings.Builder
	lines := 0
	for b.Len()+len(tokenLine)+len(padding) < betterleaksChunkSize {
		lines++
		fmt.Fprintf(&b, "filler line %08d\n", lines)
	}
	b.WriteString(tokenLine + padding + "done\n")
	path, rel := writeLog(t, b.String())

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "asaas-api-token", Location: Location{File: rel, Line: lines + 1}},
	}, findings)
}

func TestBetterleaksFindsMultiLinePrivateKey(t *testing.T) {
	path, rel := writeLog(t, "starting\n"+fakePrivateKey(8)+"done\n")

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "private-key", Location: Location{File: rel, Line: 2}},
	}, findings)
}

// The cephx key line lies in both chunks, and the private key starts in the
// first and ends in the second.
func TestBetterleaksPrivateKeyAcrossChunkBoundary(t *testing.T) {
	var b strings.Builder
	lines := 0
	for b.Len() < betterleaksChunkSize-300 {
		lines++
		fmt.Fprintf(&b, "filler line %08d\n", lines)
	}
	b.WriteString("key = " + fakeCephxKey(t, 1, 1) + "\n")
	b.WriteString(fakePrivateKey(8))
	b.WriteString("done\n")
	require.Greater(t, b.Len(), betterleaksChunkSize+100)
	path, rel := writeLog(t, b.String())

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "rook-cephx-key", Location: Location{File: rel, Line: lines + 1}},
		{Detector: d.Name(), What: "private-key", Location: Location{File: rel, Line: lines + 2}},
	}, findings)
}

// A line too long for one chunk is cut betterleaksChunkSize+betterleaksOverlap
// bytes after it starts, since it is read in betterleaksReadSize pieces that
// divide that length. The key lies across the cut.
func TestBetterleaksKeyAcrossChunkBoundaryInLongLine(t *testing.T) {
	require.Zero(t, (betterleaksChunkSize+betterleaksOverlap)%betterleaksReadSize)
	prefix := strings.Repeat("x ", (betterleaksChunkSize+betterleaksOverlap-20)/2)
	path, rel := writeLog(t, "starting\n"+prefix+fakeCephxKey(t, 1, 1)+" "+strings.Repeat("y ", betterleaksChunkSize)+"\ndone\n")

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Equal(t, []Finding{
		{Detector: d.Name(), What: "rook-cephx-key", Location: Location{File: rel, Line: 2}},
	}, findings)
}

func TestBetterleaksFindingNeverContainsValue(t *testing.T) {
	values := []string{fakeCephxKey(t, 1, 1), fakeCephxKey(t, 2, 2), githubToken}
	path, rel := writeLog(t, strings.Join(values, "\n")+"\n")

	findings, err := newBetterleaks(t).ScanFile(path, rel)
	require.NoError(t, err)
	require.Len(t, findings, len(values))

	for _, f := range findings {
		s := fmt.Sprintf("%+v", f)
		for i, v := range values {
			assert.NotContains(t, s, v, "value %d", i)
		}
	}
}

func TestBetterleaksMissingFile(t *testing.T) {
	_, err := newBetterleaks(t).ScanFile(filepath.Join(t.TempDir(), "missing.log"), "missing.log")
	require.Error(t, err)
}

func TestBetterleaksFindsS3SecretKey(t *testing.T) {
	// Each line holds KEY where the key goes.
	shapes := []struct{ name, line string }{
		{"query parameter between others", rgwAccessLogPrefix + `"PUT /admin/user?access-key=` + fakeS3AccessKey(1) + `&format=json&key-type=s3&secret-key=KEY&uid=user1 HTTP/1.1" 200 275`},
		{"first query parameter", rgwAccessLogPrefix + `"PUT /admin/user?secret-key=KEY&uid=user1 HTTP/1.1" 200 275`},
		{"last query parameter", rgwAccessLogPrefix + `"PUT /admin/user?uid=user1&secret-key=KEY HTTP/1.1" 200 275`},
		{"query parameter before a quote", `{"uri": "/admin/user?uid=user1&secret-key=KEY"}`},
		{"query parameter at line end", `PUT /admin/user?uid=user1&secret-key=KEY`},
		{"--secret-key=", radosgwAdminPrefix + `--secret-key=KEY --system`},
		{"--secret-key and value", radosgwAdminPrefix + `--secret-key KEY --system`},
		{"--secret=", radosgwAdminPrefix + `--secret=KEY --system`},
		{"--secret and value", radosgwAdminPrefix + `--secret KEY --system`},
		{"JSON", `        "secret_key": "KEY"`},
		{"escaped JSON", `msg="output: {\"secret_key\": \"KEY\"}"`},
		{"JSON-escaped query parameter", `{"uri": "/admin/user?uid=user1\u0026secret-key=KEY\u0026format=json"}`},
		{"shell-quoted flag", radosgwAdminPrefix + `'--secret-key=KEY' --system`},
		{"--secret and shell-quoted value", radosgwAdminPrefix + `--secret 'KEY' --system`},
	}
	keys := []struct{ name, key string }{
		{"ceph key", fakeS3SecretKey(1)},
		{"realm key", fakeRealmSecretKey(1)},
	}
	type testCase struct{ name, line, secret string }
	var tests []testCase
	for _, s := range shapes {
		for _, k := range keys {
			tests = append(tests, testCase{s.name + ", " + k.name, strings.ReplaceAll(s.line, "KEY", k.key), k.key})
		}
	}
	userKey := fakeS3SecretKey(2)[:37] + "+/="
	tests = append(tests,
		testCase{"--secret-key=, user key", radosgwAdminPrefix + `--secret-key=` + userKey + ` --system`, userKey},
		testCase{"query parameter, URL-encoded user key", rgwAccessLogPrefix + `"PUT /admin/user?secret-key=` + url.QueryEscape(userKey) + `&uid=user1 HTTP/1.1" 200 275`, url.QueryEscape(userKey)},
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, rel := writeLog(t, "starting\n"+tt.line+"\ndone\n")

			d := newBetterleaks(t)
			findings, err := d.ScanFile(path, rel)
			require.NoError(t, err)

			assert.Contains(t, findings, Finding{Detector: d.Name(), What: s3SecretKeyRule, Location: Location{File: rel, Line: 2}})
			assert.Equal(t, []string{tt.secret}, ruleSecrets(t, s3SecretKeyRule, tt.line), "the secret is the key alone")
		})
	}
}

func TestBetterleaksFindsS3SecretKeyAtEndOfFile(t *testing.T) {
	path, rel := writeLog(t, "starting\nPUT /admin/user?uid=user1&secret-key="+fakeS3SecretKey(1))

	d := newBetterleaks(t)
	findings, err := d.ScanFile(path, rel)
	require.NoError(t, err)

	assert.Contains(t, findings, Finding{Detector: d.Name(), What: s3SecretKeyRule, Location: Location{File: rel, Line: 2}})
}

func TestBetterleaksS3SecretKeyIgnores(t *testing.T) {
	tests := []struct{ name, line string }{
		{"redacted --secret-key=", radosgwAdminPrefix + `--secret-key=_REDACTED-38-bytes_ --system`},
		{"redacted --secret-key and value", radosgwAdminPrefix + `--secret-key _REDACTED-38-bytes_ --system`},
		{"redacted --secret=", radosgwAdminPrefix + `--secret=_REDACTED-40-bytes_ --system`},
		{"redacted --secret and value", radosgwAdminPrefix + `--secret _REDACTED-40-bytes_ --system`},
		{"redacted shell-quoted flag", radosgwAdminPrefix + `'--secret-key=_REDACTED-38-bytes_' --system`},
		{"access key", `access-key=` + fakeS3SecretKey(1)},
		{"key of 15 characters", rgwAccessLogPrefix + `"PUT /admin/user?secret-key=` + fakeS3SecretKey(1)[:15] + `&uid=user1 HTTP/1.1" 200 275`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, rel := writeLog(t, "starting\n"+tt.line+"\ndone\n")

			findings, err := newBetterleaks(t).ScanFile(path, rel)
			require.NoError(t, err)

			assert.NotContains(t, ruleIDs(findings), s3SecretKeyRule)
		})
	}
}

// credentialHash stands for the SHA-256 of an EC2 access key ID, by which
// keystone names a credential.
var credentialHash = fmt.Sprintf("%x", sha256.Sum256([]byte("an EC2 access key ID")))

func TestBetterleaksIgnoresNonSecrets(t *testing.T) {
	claim := fakeUID(1)
	volume := "pvc-" + claim
	tests := []struct{ name, line string }{
		{"provisioner retrying a claim", `I1121 15:59:24.111082       1 controller.go:986] "Retrying syncing claim" key="` + claim + `" failures=3`},
		{"provisioner retrying a claim below the threshold", `I1121 15:59:24.111082       1 controller.go:989] "Retrying syncing claim because failures < threshold" key="` + claim + `" failures=3 threshold=15`},
		{"provisioner giving up on a claim", `E1121 15:59:24.111082       1 controller.go:992] "Giving up syncing claim because failures >= threshold" key="` + claim + `" failures=15 threshold=15`},
		{"provisioner retrying a volume", `I1121 15:59:24.111082       1 controller.go:1036] "Retrying syncing volume" key="` + volume + `" failures=3`},
		{"provisioner retrying a volume below the threshold", `I1121 15:59:24.111082       1 controller.go:1039] "Retrying syncing volume because failures < threshold" key="` + volume + `" failures=3 threshold=15`},
		{"provisioner giving up on a volume", `I1121 15:59:24.111082       1 controller.go:1042] "Giving up syncing volume because failures >= threshold" key="` + volume + `" failures=15 threshold=15`},
		{"keystone missing a credential", `{"message": "Could not find credential: ` + credentialHash + `.", "asctime": "2026-11-21 16:04:08,899", "name": "keystone.server.flask.application", "levelname": "WARNING"}`},
		{"radosgw-admin zone create", `2026-11-21 15:59:24.111082 D | exec: Running command: radosgw-admin zone create --rgw-realm=realm-a --rgw-zonegroup=zonegroup-a --rgw-zone=zone-a --endpoints=http://rgw-a:80 --access-key=` + fakeRealmAccessKey(1) + ` --secret-key=_REDACTED-38-bytes_ --master --cluster=rook-ceph`},
		{"radosgw-admin user create", radosgwAdminPrefix + `--access-key=` + fakeRealmAccessKey(2) + ` --secret-key=_REDACTED-38-bytes_ --system --cluster=rook-ceph`},
		{"radosgw-admin dashboard user create", `2026-11-21 15:59:24.111082 D | exec: Running command: radosgw-admin user create --uid dashboard-admin --display-name dashboard-admin --system --access-key ` + fakeS3AccessKey(1) + ` --secret _REDACTED-40-bytes_ --cluster=rook-ceph`},
		{"redaction marker outside radosgw-admin", `token: _REDACTED-40-bytes_`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, rel := writeLog(t, "starting\n"+tt.line+"\ndone\n")

			findings, err := newBetterleaks(t).ScanFile(path, rel)
			require.NoError(t, err)

			assert.Empty(t, findings)
		})
	}
}

func TestBetterleaksReportsNearMissesOfNonSecrets(t *testing.T) {
	tests := []struct{ name, line, rule string }{
		{"provisioner key of credential shape", `I1121 15:59:24.111082       1 controller.go:986] "Retrying syncing claim" key="` + fakeS3SecretKey(3) + `" failures=3`, "generic-api-key"},
		{"UID in another provisioner message", `I1121 15:59:24.111082       1 controller.go:1400] "Started provisioning" key="` + fakeUID(1) + `"`, "generic-api-key"},
		{"radosgw-admin with an unredacted secret key", `2026-11-21 15:59:24.111082 D | exec: Running command: radosgw-admin zone create --rgw-realm=realm-a --rgw-zonegroup=zonegroup-a --rgw-zone=zone-a --endpoints=http://rgw-a:80 --access-key=` + fakeRealmAccessKey(1) + ` --secret-key=` + fakeRealmSecretKey(1) + ` --master --cluster=rook-ceph`, s3SecretKeyRule},
		// The access key's generic-api-key match is exempt, the token's on the
		// same line is not.
		{"radosgw-admin with an access key and a token", radosgwAdminPrefix + `--access-key=` + fakeRealmAccessKey(2) + ` --system token=` + fakeS3SecretKey(4), "generic-api-key"},
		{"access key outside radosgw-admin", `access-key=` + fakeRealmAccessKey(3), "generic-api-key"},
		{"64 hex digits after api_key=", `api_key=` + credentialHash, "generic-api-key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, rel := writeLog(t, "starting\n"+tt.line+"\ndone\n")

			d := newBetterleaks(t)
			findings, err := d.ScanFile(path, rel)
			require.NoError(t, err)

			assert.Equal(t, []Finding{{Detector: d.Name(), What: tt.rule, Location: Location{File: rel, Line: 2}}}, findings)
		})
	}
}
