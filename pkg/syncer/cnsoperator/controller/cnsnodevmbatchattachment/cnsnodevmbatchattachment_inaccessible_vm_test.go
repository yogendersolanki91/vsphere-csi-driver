/*
Copyright 2026 The Kubernetes Authors.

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

package cnsnodevmbatchattachment

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vmoperatortypes "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/vsphere-csi-driver/v3/pkg/apis/cnsoperator/cnsnodevmbatchattachment/v1alpha1"
	cnsvsphere "sigs.k8s.io/vsphere-csi-driver/v3/pkg/common/cns-lib/vsphere"
	"sigs.k8s.io/vsphere-csi-driver/v3/pkg/common/config"
	commontypes "sigs.k8s.io/vsphere-csi-driver/v3/pkg/common/types"
	"sigs.k8s.io/vsphere-csi-driver/v3/pkg/common/unittestcommon"
	"sigs.k8s.io/vsphere-csi-driver/v3/pkg/csi/service/common"
	"sigs.k8s.io/vsphere-csi-driver/v3/pkg/csi/service/common/commonco"
	cnsoperatortypes "sigs.k8s.io/vsphere-csi-driver/v3/pkg/syncer/cnsoperator/types"
)

func wireVMLookupsToSimulator(t *testing.T, client *vim25.Client) {
	t.Helper()
	restoreVMLookups(t)
	finder := find.NewFinder(client)
	GetVMFromVcenter = func(ctx context.Context, uuid string,
		_ *config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		dcs, err := finder.DatacenterList(ctx, "*")
		if err != nil {
			return nil, err
		}
		var lookupErrors []error
		for _, dc := range dcs {
			vm, err := (&cnsvsphere.Datacenter{Datacenter: dc}).GetVirtualMachineByUUID(ctx, uuid, true)
			if err == nil {
				return vm, nil
			}
			if !errors.Is(err, cnsvsphere.ErrVMNotFound) {
				lookupErrors = append(lookupErrors, err)
			}
		}
		if len(lookupErrors) != 0 {
			return nil, errors.Join(lookupErrors...)
		}
		return nil, cnsvsphere.ErrVMNotFound
	}
	GetVMFromVcenterByMoRef = func(ctx context.Context, instanceUUID string, vmMoRef string,
		_ *config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		vc := &cnsvsphere.VirtualCenter{
			Client: &govmomi.Client{Client: client},
			Config: &cnsvsphere.VirtualCenterConfig{Host: commontypes.NewFQDN("vc.example")},
		}
		vm, err := common.GetSavedAttachmentVM(ctx, vc, map[string]string{
			common.AttributeVmMoRef:             vmMoRef,
			common.AttributeVmUUID:              instanceUUID,
			common.AttributeVCenterInstanceUUID: client.ServiceContent.About.InstanceUuid,
		}, true)
		if err != nil {
			return nil, errors.New(status.Convert(err).Message())
		}
		return vm, nil
	}
}

func newInaccessibleVMEnvironment(t *testing.T, ctx context.Context, client *vim25.Client,
	deleting bool) (*Reconciler, *simulator.VirtualMachine, reconcile.Request) {
	t.Helper()
	vms, err := find.NewFinder(client).VirtualMachineList(ctx, "/*/vm/*")
	require.NoError(t, err)
	simVM := simulator.Map(ctx).Get(vms[0].Reference()).(*simulator.VirtualMachine)

	instance := setupTestCnsNodeVMBatchAttachment()
	instance.Spec.InstanceUUID = simVM.Config.InstanceUuid
	r := setTestEnvironment(&instance, deleting)

	vmCr := &vmoperatortypes.VirtualMachine{}
	key := types.NamespacedName{Name: testCnsNodeVMBatchAttachmentName, Namespace: testNamespace}
	require.NoError(t, r.vmOperatorClient.Get(ctx, key, vmCr))
	vmCr.Status.InstanceUUID = simVM.Config.InstanceUuid
	vmCr.Status.UniqueID = vms[0].Reference().Value
	require.NoError(t, r.vmOperatorClient.Update(ctx, vmCr))

	wireVMLookupsToSimulator(t, client)
	origClientFunc := newClientFunc
	t.Cleanup(func() { newClientFunc = origClientFunc })
	newClientFunc = func(context.Context) (kubernetes.Interface, error) { return getClientSetWithPvc(), nil }
	commonco.ContainerOrchestratorUtility = &unittestcommon.FakeK8SOrchestrator{}

	return r, simVM, reconcile.Request{NamespacedName: key}
}

func fetchBatchInstance(t *testing.T, ctx context.Context, r *Reconciler,
	req reconcile.Request) *v1alpha1.CnsNodeVMBatchAttachment {
	t.Helper()
	instance := &v1alpha1.CnsNodeVMBatchAttachment{}
	err := r.client.Get(ctx, req.NamespacedName, instance)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return instance
}

func hasBatchFinalizer(instance *v1alpha1.CnsNodeVMBatchAttachment) bool {
	return instance != nil && controllerutil.ContainsFinalizer(instance, cnsoperatortypes.CNSFinalizer)
}

func TestDeleteWithInaccessibleVMWhoseUUIDLookupReturnsNothing(t *testing.T) {
	model := simulator.VPX()
	model.Machine = 1
	err := model.Run(func(ctx context.Context, client *vim25.Client) error {
		t.Run("finalizer is held while the VM is inaccessible and released once it recovers", func(t *testing.T) {
			r, simVM, req := newInaccessibleVMEnvironment(t, ctx, client, true)
			restore := unittestcommon.MakeSimulatedVMInaccessible(ctx, client, simVM.Self)

			for i := 0; i < 2; i++ {
				res, err := r.Reconcile(ctx, req)
				assert.NoError(t, err)
				assert.NotZero(t, res.RequeueAfter, "inaccessible VM must be retried")
				instance := fetchBatchInstance(t, ctx, r, req)
				if assert.NotNil(t, instance, "instance was released while its VM still exists") {
					assert.True(t, hasBatchFinalizer(instance))
					if assert.NotEmpty(t, instance.Status.Conditions) {
						assert.Contains(t, instance.Status.Conditions[0].Message, "not accessible")
					}
				}
			}

			restore()

			_, err := r.Reconcile(ctx, req)
			assert.NoError(t, err)
			assert.False(t, hasBatchFinalizer(fetchBatchInstance(t, ctx, r, req)))
		})

		t.Run("finalizer is released when the VM is really deleted even though its CR remains", func(t *testing.T) {
			r, simVM, req := newInaccessibleVMEnvironment(t, ctx, client, true)
			unittestcommon.MakeSimulatedVMInaccessible(ctx, client, simVM.Self)

			_, err := r.Reconcile(ctx, req)
			assert.NoError(t, err)
			assert.True(t, hasBatchFinalizer(fetchBatchInstance(t, ctx, r, req)))

			simulator.Map(ctx).Remove(simulator.NewContext(), simVM.Self)

			_, err = r.Reconcile(ctx, req)
			assert.NoError(t, err)
			assert.False(t, hasBatchFinalizer(fetchBatchInstance(t, ctx, r, req)))
		})
		return nil
	})
	require.NoError(t, err)
}

func TestAttachWithInaccessibleVMReportsErrorInsteadOfDeletedVM(t *testing.T) {
	model := simulator.VPX()
	model.Machine = 1
	err := model.Run(func(ctx context.Context, client *vim25.Client) error {
		r, simVM, req := newInaccessibleVMEnvironment(t, ctx, client, false)
		unittestcommon.MakeSimulatedVMInaccessible(ctx, client, simVM.Self)

		res, err := r.Reconcile(ctx, req)

		assert.NoError(t, err)
		assert.NotZero(t, res.RequeueAfter)
		instance := fetchBatchInstance(t, ctx, r, req)
		require.NotNil(t, instance)
		if assert.NotEmpty(t, instance.Status.Conditions) {
			assert.Contains(t, instance.Status.Conditions[0].Message, "not accessible")
			assert.NotContains(t, instance.Status.Conditions[0].Message, "does not exist")
		}
		return nil
	})
	require.NoError(t, err)
}
