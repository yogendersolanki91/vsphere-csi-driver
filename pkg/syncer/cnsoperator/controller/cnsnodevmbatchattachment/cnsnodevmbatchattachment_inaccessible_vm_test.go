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
	"fmt"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

const ownerVmCrUID = types.UID("owner-vm-cr-uid")

func ownedInstance() v1alpha1.CnsNodeVMBatchAttachment {
	instance := setupTestCnsNodeVMBatchAttachment()
	instance.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "vmoperator.vmware.com/v1alpha5", Kind: "VirtualMachine",
		Name: testCnsNodeVMBatchAttachmentName, UID: ownerVmCrUID,
	}}
	return instance
}

func replaceVmCr(t *testing.T, r *Reconciler, uid types.UID, statusInstanceUUID, uniqueID string, deleting bool) {
	t.Helper()
	key := types.NamespacedName{Name: testCnsNodeVMBatchAttachmentName, Namespace: testNamespace}
	existing := &vmoperatortypes.VirtualMachine{}
	require.NoError(t, r.vmOperatorClient.Get(context.TODO(), key, existing))
	require.NoError(t, r.vmOperatorClient.Delete(context.TODO(), existing))
	vm := &vmoperatortypes.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: uid},
		Status: vmoperatortypes.VirtualMachineStatus{
			InstanceUUID: statusInstanceUUID, UniqueID: uniqueID,
		},
	}
	if deleting {
		vm.Finalizers = []string{"vmoperator.vmware.com/virtualmachine"}
	}
	require.NoError(t, r.vmOperatorClient.Create(context.TODO(), vm))
	if deleting {
		require.NoError(t, r.vmOperatorClient.Delete(context.TODO(), vm))
	}
	stored := &vmoperatortypes.VirtualMachine{}
	require.NoError(t, r.vmOperatorClient.Get(context.TODO(), key, stored))
	require.Equal(t, deleting, stored.DeletionTimestamp != nil, "fixture lost its deletion timestamp")
}

func TestGetVmObjectUsesOwnerVmCrWhoseStatusWasWiped(t *testing.T) {
	restoreVMLookups(t)
	moRefVM := &cnsvsphere.VirtualMachine{UUID: "by-moref"}
	GetVMFromVcenter = func(context.Context, string, *config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		return nil, cnsvsphere.ErrVMNotFound
	}
	var gotMoRef string
	GetVMFromVcenterByMoRef = func(_ context.Context, _ string, vmMoRef string,
		_ *config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		gotMoRef = vmMoRef
		return moRefVM, nil
	}
	instance := ownedInstance()
	r := setTestEnvironment(&instance, false)
	replaceVmCr(t, r, ownerVmCrUID, "", "vm-82", false)

	vm, gone, err := getVmObject(context.TODO(), r.vmOperatorClient, &config.ConfigurationInfo{}, &instance)

	assert.NoError(t, err)
	assert.Equal(t, moRefVM, vm)
	assert.False(t, gone)
	assert.Equal(t, "vm-82", gotMoRef)
}

func TestGetVmObjectIgnoresVmCrThatDoesNotOwnTheInstance(t *testing.T) {
	restoreVMLookups(t)
	GetVMFromVcenter = func(context.Context, string, *config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		return nil, cnsvsphere.ErrVMNotFound
	}
	GetVMFromVcenterByMoRef = func(context.Context, string, string,
		*config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		t.Fatal("must not use the reference of a VM CR that does not own the instance")
		return nil, nil
	}
	instance := ownedInstance()
	r := setTestEnvironment(&instance, false)
	replaceVmCr(t, r, types.UID("another-vm-cr-uid"), "test-uuid", "vm-99", false)

	vm, gone, err := getVmObject(context.TODO(), r.vmOperatorClient, &config.ConfigurationInfo{}, &instance)

	assert.NoError(t, err)
	assert.Nil(t, vm)
	assert.False(t, gone)
}

func reconcileDeletingOwned(t *testing.T, statusInstanceUUID, uniqueID string, vmCrDeleting bool,
	byMoRef func(context.Context, string, string, *config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error),
) *v1alpha1.CnsNodeVMBatchAttachment {
	t.Helper()
	instance := ownedInstance()
	r := setTestEnvironment(&instance, true)
	replaceVmCr(t, r, ownerVmCrUID, statusInstanceUUID, uniqueID, vmCrDeleting)
	restoreVMLookups(t)
	origClientFunc := newClientFunc
	t.Cleanup(func() { newClientFunc = origClientFunc })
	newClientFunc = func(context.Context) (kubernetes.Interface, error) { return getClientSetWithPvc(), nil }
	commonco.ContainerOrchestratorUtility = &unittestcommon.FakeK8SOrchestrator{}
	GetVMFromVcenter = func(context.Context, string, *config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		return nil, cnsvsphere.ErrVMNotFound
	}
	GetVMFromVcenterByMoRef = byMoRef
	req := reconcile.Request{NamespacedName: types.NamespacedName{
		Name: testCnsNodeVMBatchAttachmentName, Namespace: testNamespace,
	}}

	_, err := r.Reconcile(context.TODO(), req)
	assert.NoError(t, err)

	updated := &v1alpha1.CnsNodeVMBatchAttachment{}
	getErr := r.client.Get(context.TODO(), req.NamespacedName, updated)
	if apierrors.IsNotFound(getErr) {
		return nil
	}
	assert.NoError(t, getErr)
	return updated
}

func TestReconcileDeleteKeepsFinalizerWhenOwnerVmCrStatusWasWipedAndVmIsInaccessible(t *testing.T) {
	updated := reconcileDeletingOwned(t, "", "vm-82", false, func(context.Context, string, string,
		*config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		return nil, fmt.Errorf("saved VM is not accessible")
	})

	if assert.NotNil(t, updated, "instance must not be released while its VM is inaccessible") {
		assert.True(t, controllerutil.ContainsFinalizer(updated, cnsoperatortypes.CNSFinalizer))
	}
}

func TestReconcileDeleteKeepsFinalizerWhenOwnerVmCrHasNoRecordedReference(t *testing.T) {
	updated := reconcileDeletingOwned(t, "", "", false, func(context.Context, string, string,
		*config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		t.Fatal("no reference is recorded, nothing to look up")
		return nil, nil
	})

	if assert.NotNil(t, updated, "instance must not be released while the owning VM CR exists") {
		assert.True(t, controllerutil.ContainsFinalizer(updated, cnsoperatortypes.CNSFinalizer))
	}
}

func TestReconcileDeleteReleasesFinalizerWhenOwnerVmCrIsBeingDeleted(t *testing.T) {
	updated := reconcileDeletingOwned(t, "", "", true, func(context.Context, string, string,
		*config.ConfigurationInfo) (*cnsvsphere.VirtualMachine, error) {
		return nil, nil
	})

	if updated != nil {
		assert.False(t, controllerutil.ContainsFinalizer(updated, cnsoperatortypes.CNSFinalizer))
	}
}
