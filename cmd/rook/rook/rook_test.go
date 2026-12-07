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

package rook

import (
	"regexp"
	"slices"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
)

func TestRedactSensitiveArgs(t *testing.T) {
	newFlags := func() *pflag.FlagSet {
		fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
		fs.String("mon-secret", "", "")
		fs.StringP("keyring", "k", "", "")
		fs.String("namespace", "", "")
		fs.BoolP("verbose", "v", false, "")
		fs.Bool("secret-from-env", false, "")
		fs.StringP("config", "c", "", "")
		return fs
	}
	filter := regexp.MustCompile(sensitiveFlagFilter)

	// Every value a case gives a sensitive flag contains this sentinel, so a leak is any output
	// token containing it.
	const sentinel = "sentinelsecret"

	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "no flags",
			args: []string{"ceph", "operator"},
			want: []string{"ceph", "operator"},
		},
		{
			name: "non-sensitive flags are unchanged",
			args: []string{"ceph", "clean", "--namespace", "rook-ceph", "--config=/etc/x", "-c", "/etc/y"},
			want: []string{"ceph", "clean", "--namespace", "rook-ceph", "--config=/etc/x", "-c", "/etc/y"},
		},
		{
			name: "long flag with equals",
			args: []string{"ceph", "clean", "host", "--mon-secret=AQBsentinelsecret=="},
			want: []string{"ceph", "clean", "host", "--mon-secret=_REDACTED_"},
		},
		{
			name: "long flag with separate value",
			args: []string{"ceph", "clean", "host", "--mon-secret", "AQBsentinelsecret==", "--namespace", "rook-ceph"},
			want: []string{"ceph", "clean", "host", "--mon-secret", "_REDACTED_", "--namespace", "rook-ceph"},
		},
		{
			name: "sensitive boolean flag consumes no value",
			args: []string{"--secret-from-env", "ceph"},
			want: []string{"--secret-from-env", "ceph"},
		},
		{
			name: "sensitive flag unknown to the flag set is assumed to take a value",
			args: []string{"--other-keyring", "AQBsentinelsecret=="},
			want: []string{"--other-keyring", "_REDACTED_"},
		},
		{
			name: "shorthand with separate value",
			args: []string{"-k", "/etc/ceph/sentinelsecret.keyring"},
			want: []string{"-k", "_REDACTED_"},
		},
		{
			name: "shorthand with attached value",
			args: []string{"-k/etc/ceph/sentinelsecret.keyring"},
			want: []string{"-k_REDACTED_"},
		},
		{
			name: "shorthand with equals",
			args: []string{"-k=/etc/ceph/sentinelsecret.keyring"},
			want: []string{"-k=_REDACTED_"},
		},
		{
			name: "shorthand after a boolean shorthand in one group",
			args: []string{"-vk", "/etc/ceph/sentinelsecret.keyring"},
			want: []string{"-vk", "_REDACTED_"},
		},
		{
			name: "shorthand inside the value of another shorthand is not a flag",
			args: []string{"-ck", "x"},
			want: []string{"-ck", "x"},
		},
		{
			name: "a long flag's separate value is consumed even when it is the terminator",
			args: []string{"--namespace", "--", "--mon-secret", "AQBsentinelsecret=="},
			want: []string{"--namespace", "--", "--mon-secret", "_REDACTED_"},
		},
		{
			name: "a long flag's separate value is consumed even when it looks like a flag",
			args: []string{"--namespace", "--mon-secret", "pos"},
			want: []string{"--namespace", "--mon-secret", "pos"},
		},
		{
			name: "a shorthand's separate value is consumed even when it is the terminator",
			args: []string{"-vc", "--", "-k", "/etc/ceph/sentinelsecret.keyring"},
			want: []string{"-vc", "--", "-k", "_REDACTED_"},
		},
		{
			name: "a boolean shorthand with an inline value ends its group",
			args: []string{"-v=true", "-k", "/etc/ceph/sentinelsecret.keyring"},
			want: []string{"-v=true", "-k", "_REDACTED_"},
		},
		{
			name: "every occurrence of a repeated flag is masked",
			args: []string{"--mon-secret", "AQBsentinelsecret1==", "--mon-secret=AQBsentinelsecret2=="},
			want: []string{"--mon-secret", "_REDACTED_", "--mon-secret=_REDACTED_"},
		},
		{
			name: "an empty inline value is masked",
			args: []string{"--mon-secret="},
			want: []string{"--mon-secret=_REDACTED_"},
		},
		{
			name: "sensitive flag at the end without a value",
			args: []string{"--mon-secret"},
			want: []string{"--mon-secret"},
		},
		{
			name: "arguments after the terminator are not flags",
			args: []string{"--", "--mon-secret", "x"},
			want: []string{"--", "--mon-secret", "x"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := slices.Clone(tt.args)
			got := redactSensitiveArgs(args, newFlags(), filter)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.args, args, "input must not be modified")
			for _, token := range got {
				assert.NotContains(t, token, sentinel, "a sensitive value survived redaction")
			}

			// Ties the sentinel check to pflag for cases pflag accepts: the final non-empty value
			// pflag assigns to each sensitive flag must carry the sentinel, or the case would not
			// exercise what it claims to.
			parsed := newFlags()
			if err := parsed.Parse(tt.args); err != nil {
				return
			}
			parsed.Visit(func(f *pflag.Flag) {
				if v := f.Value.String(); filter.MatchString(f.Name) && f.NoOptDefVal == "" && v != "" {
					assert.Contains(t, v, sentinel, "pflag assigned --%s=%q, which lacks the sentinel", f.Name, v)
				}
			})
		})
	}
}
