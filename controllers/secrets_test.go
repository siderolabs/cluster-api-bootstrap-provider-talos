// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	talosclientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	talosmachine "github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	bootstrapv1beta1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta1"
)

// TestReconcileClientConfigConcurrentWrite simulates another reconcile which writes the secret
// while a control plane machine is going away.
func TestReconcileClientConfigConcurrentWrite(t *testing.T) {
	const (
		namespace  = "default"
		secretName = "test-talosconfig"
	)

	for _, tt := range []struct {
		name         string
		secretExists bool
		// afterList runs the concurrent write right after the machines are listed, otherwise right before the secret is written.
		afterList      bool
		alwaysConflict bool
	}{
		{name: "update conflict", secretExists: true},
		{name: "write after listing machines", secretExists: true, afterList: true},
		{name: "create conflict"},
		{name: "persistent conflict", secretExists: true, alwaysConflict: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			cluster := &capiv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test"}}
			config := &bootstrapv1beta1.TalosConfig{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-cp"},
				Spec:       bootstrapv1beta1.TalosConfigSpec{GenerateType: talosmachine.TypeControlPlane.String()},
			}

			newMachine := func(name, addr string) *capiv1.Machine {
				return &capiv1.Machine{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      name,
						Labels: map[string]string{
							capiv1.ClusterNameLabel:         cluster.Name,
							capiv1.MachineControlPlaneLabel: "",
						},
					},
					Spec: capiv1.MachineSpec{ClusterName: cluster.Name},
					Status: capiv1.MachineStatus{
						Addresses: capiv1.MachineAddresses{{Type: capiv1.MachineInternalIP, Address: addr}},
					},
				}
			}

			removed := newMachine("cp-2", "10.5.0.3")
			objects := []client.Object{cluster, config, newMachine("cp-1", "10.5.0.2"), removed}

			if tt.secretExists {
				objects = append(objects, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: secretName},
					Data:       map[string][]byte{"talosconfig": []byte("old")},
				})
			}

			var (
				raced  bool
				writes int
			)

			race := func(c client.Client) {
				if raced {
					return
				}

				raced = true

				require.NoError(t, c.Delete(ctx, removed.DeepCopy()))

				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: secretName}}

				if tt.secretExists {
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(secret), secret))
				}

				secret.Data = map[string][]byte{"talosconfig": []byte("concurrent")}

				if tt.secretExists {
					require.NoError(t, c.Update(ctx, secret))
				} else {
					require.NoError(t, c.Create(ctx, secret))
				}
			}

			base := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()

			r := &TalosConfigReconciler{
				Client: interceptor.NewClient(base, interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						err := c.List(ctx, list, opts...)

						if _, ok := list.(*capiv1.MachineList); ok && tt.afterList {
							race(base)
						}

						return err
					},
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if obj.GetName() == secretName {
							writes++

							race(base)
						}

						return c.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						writes++

						if tt.alwaysConflict {
							return k8serrors.NewConflict(corev1.Resource("secrets"), obj.GetName(), nil)
						}

						race(base)

						return c.Update(ctx, obj, opts...)
					},
				}),
			}

			scope := &TalosConfigScope{Config: config, Cluster: cluster}

			bundle, err := secrets.NewBundle(secrets.NewFixedClock(time.Now()), defaultVersionContract)
			require.NoError(t, err)
			require.NoError(t, r.writeSecretsBundleSecret(ctx, scope, cluster.Name+"-talos", bundle))

			err = r.reconcileClientConfig(ctx, logr.Discard(), scope)

			if tt.alwaysConflict {
				// the error is reported, so that the reconcile is requeued
				require.True(t, k8serrors.IsConflict(err), "unexpected error: %v", err)
				assert.Greater(t, writes, 1)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, 2, writes)

			var secret corev1.Secret

			require.NoError(t, base.Get(ctx, client.ObjectKey{Namespace: namespace, Name: secretName}, &secret))

			clientConfig, err := talosclientconfig.FromString(string(secret.Data["talosconfig"]))
			require.NoError(t, err)
			require.Contains(t, clientConfig.Contexts, clientConfig.Context)
			assert.Equal(t, []string{"10.5.0.2"}, clientConfig.Contexts[clientConfig.Context].Endpoints)
		})
	}
}
