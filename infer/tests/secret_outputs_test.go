// Copyright 2026, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tests

import (
	"context"
	"testing"

	"github.com/blang/semver"
	"github.com/pulumi/pulumi/sdk/v3/go/common/tokens"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	p "github.com/pulumi/pulumi-go-provider"
	"github.com/pulumi/pulumi-go-provider/infer"
	"github.com/pulumi/pulumi-go-provider/integration"
)

// SecretOutputs has output fields tagged as secret, both at the top level and inside nested
// objects. The inputs carry no secrets, so all secretness must come from the tags.
type SecretOutputs struct{}

type SecretOutputsArgs struct {
	Value string `pulumi:"value"`
}

type SecretOutputsCreds struct {
	User string `pulumi:"user"`
	Key  string `pulumi:"key" provider:"secret"`
}

type SecretOutputsState struct {
	SecretOutputsArgs
	Token     string                        `pulumi:"token" provider:"secret"`
	Creds     SecretOutputsCreds            `pulumi:"creds"`
	CredsList []SecretOutputsCreds          `pulumi:"credsList"`
	CredsMap  map[string]SecretOutputsCreds `pulumi:"credsMap"`
}

func secretOutputsState(value string) SecretOutputsState {
	creds := SecretOutputsCreds{User: "u-" + value, Key: "p-" + value}
	return SecretOutputsState{
		SecretOutputsArgs: SecretOutputsArgs{Value: value},
		Token:             "t-" + value,
		Creds:             creds,
		CredsList:         []SecretOutputsCreds{creds},
		CredsMap:          map[string]SecretOutputsCreds{"k": creds},
	}
}

func (SecretOutputs) Create(
	_ context.Context, req infer.CreateRequest[SecretOutputsArgs],
) (infer.CreateResponse[SecretOutputsState], error) {
	return infer.CreateResponse[SecretOutputsState]{
		ID:     "id",
		Output: secretOutputsState(req.Inputs.Value),
	}, nil
}

func (SecretOutputs) Update(
	_ context.Context, req infer.UpdateRequest[SecretOutputsArgs, SecretOutputsState],
) (infer.UpdateResponse[SecretOutputsState], error) {
	return infer.UpdateResponse[SecretOutputsState]{
		Output: secretOutputsState(req.Inputs.Value),
	}, nil
}

func (SecretOutputs) Read(
	_ context.Context, req infer.ReadRequest[SecretOutputsArgs, SecretOutputsState],
) (infer.ReadResponse[SecretOutputsArgs, SecretOutputsState], error) {
	return infer.ReadResponse[SecretOutputsArgs, SecretOutputsState]{
		ID:     req.ID,
		Inputs: req.Inputs,
		State:  secretOutputsState(req.Inputs.Value),
	}, nil
}

// SecretOutputsDefaultRead has the same shape as SecretOutputs, but uses the default Read.
type SecretOutputsDefaultRead struct{}

func (SecretOutputsDefaultRead) Create(
	ctx context.Context, req infer.CreateRequest[SecretOutputsArgs],
) (infer.CreateResponse[SecretOutputsState], error) {
	return SecretOutputs{}.Create(ctx, req)
}

// SecretOutputsNeverSecret has the same shape as SecretOutputs, but wires its top-level secret
// output as never secret.
type SecretOutputsNeverSecret struct{}

func (SecretOutputsNeverSecret) Create(
	ctx context.Context, req infer.CreateRequest[SecretOutputsArgs],
) (infer.CreateResponse[SecretOutputsState], error) {
	return SecretOutputs{}.Create(ctx, req)
}

func (SecretOutputsNeverSecret) WireDependencies(
	f infer.FieldSelector, _ *SecretOutputsArgs, state *SecretOutputsState,
) {
	f.OutputField(&state.Token).NeverSecret()
}

// secretOutputsWire is the wire form of secretOutputsState. If secret is true, the tagged fields
// are marked as secret.
func secretOutputsWire(value string, secret bool) property.Map {
	creds := property.New(map[string]property.Value{
		"user": property.New("u-" + value),
		"key":  property.New("p-" + value).WithSecret(secret),
	})
	return property.NewMap(map[string]property.Value{
		"value":     property.New(value),
		"token":     property.New("t-" + value).WithSecret(secret),
		"creds":     creds,
		"credsList": property.New([]property.Value{creds}),
		"credsMap":  property.New(map[string]property.Value{"k": creds}),
	})
}

func secretOutputsProvider(t *testing.T) integration.Server {
	s, err := integration.NewServer(t.Context(),
		"test",
		semver.MustParse("1.0.0"),
		integration.WithProvider(infer.Provider(infer.Options{
			Resources: []infer.InferredResource{
				infer.Resource(SecretOutputs{}),
				infer.Resource(SecretOutputsDefaultRead{}),
				infer.Resource(SecretOutputsNeverSecret{}),
			},
			ModuleMap: map[tokens.ModuleName]tokens.ModuleName{"tests": "index"},
		})),
	)
	require.NoError(t, err)
	return s
}

func TestSecretOutputs(t *testing.T) {
	t.Parallel()

	inputs := property.NewMap(map[string]property.Value{"value": property.New("v")})

	t.Run("create", func(t *testing.T) {
		t.Parallel()
		resp, err := secretOutputsProvider(t).Create(p.CreateRequest{
			Urn:        urn("SecretOutputs", "create"),
			Properties: inputs,
		})
		require.NoError(t, err)
		assert.Equal(t, p.CreateResponse{ID: "id", Properties: secretOutputsWire("v", true)}, resp)
	})

	t.Run("update", func(t *testing.T) {
		t.Parallel()
		resp, err := secretOutputsProvider(t).Update(p.UpdateRequest{
			ID:     "id",
			Urn:    urn("SecretOutputs", "update"),
			State:  secretOutputsWire("old", false),
			Inputs: inputs,
		})
		require.NoError(t, err)
		assert.Equal(t, p.UpdateResponse{Properties: secretOutputsWire("v", true)}, resp)
	})

	t.Run("read", func(t *testing.T) {
		t.Parallel()
		for _, typ := range []string{"SecretOutputs", "SecretOutputsDefaultRead"} {
			resp, err := secretOutputsProvider(t).Read(p.ReadRequest{
				ID:         "id",
				Urn:        urn(typ, "read"),
				Properties: secretOutputsWire("v", false),
				Inputs:     inputs,
			})
			require.NoError(t, err)
			assert.Equal(t, p.ReadResponse{
				ID:         "id",
				Properties: secretOutputsWire("v", true),
				Inputs:     inputs,
			}, resp, typ)
		}
	})

	// NeverSecret on a field overrides the field's own secret tag, but not the secret tags of
	// fields nested inside other outputs.
	t.Run("never-secret", func(t *testing.T) {
		t.Parallel()
		resp, err := secretOutputsProvider(t).Create(p.CreateRequest{
			Urn:        urn("SecretOutputsNeverSecret", "create"),
			Properties: inputs,
		})
		require.NoError(t, err)
		assert.Equal(t, p.CreateResponse{
			ID:         "id",
			Properties: secretOutputsWire("v", true).Set("token", property.New("t-v")),
		}, resp)
	})
}
