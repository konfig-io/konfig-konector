/*
Copyright 2026.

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

package route53

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
)

func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		`www.example.com.`:       `www.example.com.`,
		`www.example.com`:        `www.example.com.`,
		`WWW.Example.COM`:        `www.example.com.`,
		`*.pb.example.com.`:      `*.pb.example.com.`,
		`\052.pb.example.com.`:   `*.pb.example.com.`,
		`\052.PB.example.com`:    `*.pb.example.com.`,
		`_dmarc.example.com.`:    `_dmarc.example.com.`,
		`a\100b.example.com.`:    `a@b.example.com.`,
		`odd\9.example.com.`:     `odd\9.example.com.`,
		`trailing\05`:            `trailing\05.`,
		`\052.\052.example.com.`: `*.*.example.com.`,
		`xn--bcher-kva.example.`: `xn--bcher-kva.example.`,
	}
	for in, want := range cases {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

type listFake struct {
	pages [][]types.ResourceRecordSet
	calls int
}

func (f *listFake) ListResourceRecordSets(_ context.Context, _ *route53.ListResourceRecordSetsInput, _ ...func(*route53.Options)) (*route53.ListResourceRecordSetsOutput, error) {
	i := f.calls
	f.calls++
	out := &route53.ListResourceRecordSetsOutput{ResourceRecordSets: f.pages[i]}
	if i+1 < len(f.pages) {
		out.IsTruncated = true
		out.NextRecordName = aws.String("next")
		out.NextRecordType = types.RRTypeA
	}
	return out, nil
}

func rr(name string, typ types.RRType) types.ResourceRecordSet {
	return types.ResourceRecordSet{Name: aws.String(name), Type: typ}
}

func TestFindRecordSet(t *testing.T) {
	ctx := context.Background()

	t.Run("wildcard spec name matches the escaped name Route53 returns", func(t *testing.T) {
		f := &listFake{pages: [][]types.ResourceRecordSet{{rr(`\052.pb.example.com.`, types.RRTypeCname)}}}
		got, err := FindRecordSet(ctx, f, "Z1", "*.pb.example.com.", "CNAME", "")
		if err != nil || got == nil {
			t.Fatalf("got %v, %v; want the wildcard record", got, err)
		}
	})

	t.Run("escaped, dotless and upper-case spec names match too", func(t *testing.T) {
		for _, name := range []string{`\052.pb.example.com.`, `*.pb.example.com`, `*.PB.Example.com.`} {
			f := &listFake{pages: [][]types.ResourceRecordSet{{rr(`\052.pb.example.com.`, types.RRTypeCname)}}}
			if got, err := FindRecordSet(ctx, f, "Z1", name, "CNAME", ""); err != nil || got == nil {
				t.Errorf("name %q: got %v, %v; want a match", name, got, err)
			}
		}
	})

	t.Run("same name, other type first", func(t *testing.T) {
		f := &listFake{pages: [][]types.ResourceRecordSet{{rr("www.example.com.", types.RRTypeA), rr("www.example.com.", types.RRTypeTxt)}}}
		got, err := FindRecordSet(ctx, f, "Z1", "www.example.com.", "TXT", "")
		if err != nil || got == nil || got.Type != types.RRTypeTxt {
			t.Fatalf("got %v, %v; want the TXT record", got, err)
		}
	})

	t.Run("a different first name means not found, without paging the zone", func(t *testing.T) {
		f := &listFake{pages: [][]types.ResourceRecordSet{
			{rr("zzz.example.com.", types.RRTypeA)},
			{rr("www.example.com.", types.RRTypeA)},
		}}
		got, err := FindRecordSet(ctx, f, "Z1", "www.example.com.", "A", "")
		if err != nil || got != nil {
			t.Fatalf("got %v, %v; want nil", got, err)
		}
		if f.calls != 1 {
			t.Errorf("list calls = %d, want 1", f.calls)
		}
	})
}
