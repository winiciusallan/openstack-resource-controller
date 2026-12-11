/*
Copyright The ORC Authors.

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

package volumesnapshot

import (
	"errors"
	"iter"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/snapshots"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v3/api/v1alpha1"
	"github.com/k-orc/openstack-resource-controller/v3/internal/osclients/mock"
	orcerrors "github.com/k-orc/openstack-resource-controller/v3/internal/util/errors"
)

func snapshotTestObjects(t *testing.T, available bool) (*orcv1alpha1.VolumeSnapshot, *orcv1alpha1.Volume, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := orcv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	obj := &orcv1alpha1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: "namespace"},
		Spec:       orcv1alpha1.VolumeSnapshotSpec{Resource: &orcv1alpha1.VolumeSnapshotResourceSpec{VolumeRef: "volume"}},
	}
	volume := &orcv1alpha1.Volume{ObjectMeta: metav1.ObjectMeta{Name: "volume", Namespace: obj.Namespace}}
	if available {
		volume.Status.ID = ptr.To("volume-id")
		volume.Status.Conditions = []metav1.Condition{{Type: orcv1alpha1.ConditionAvailable, Status: metav1.ConditionTrue}}
	}
	return obj, volume, fake.NewClientBuilder().WithScheme(scheme).WithObjects(volume).Build()
}

func TestCreateResource(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(map[bool]string{false: "minimal", true: "full"}[full], func(t *testing.T) {
			obj, volume, k8sClient := snapshotTestObjects(t, true)
			// Pre-existing guard avoids making fake-client SSA support part of this test.
			volume.Finalizers = []string{finalizer}
			if err := k8sClient.Update(t.Context(), volume); err != nil {
				t.Fatal(err)
			}
			want := snapshots.CreateOpts{Name: obj.Name, VolumeID: "volume-id", Metadata: map[string]string{}}
			if full {
				obj.Spec.Resource.Name = ptr.To(orcv1alpha1.OpenStackName("override"))
				obj.Spec.Resource.Description = ptr.To("description")
				obj.Spec.Resource.Force = ptr.To(true)
				obj.Spec.Resource.Metadata = []orcv1alpha1.VolumeMetadata{{Name: "key", Value: "value"}, {Name: "other", Value: ""}}
				want.Name, want.Description, want.Force = "override", "description", true
				want.Metadata = map[string]string{"key": "value", "other": ""}
			}
			osClient := mock.NewMockVolumeSnapshotClient(gomock.NewController(t))
			expected := &snapshots.Snapshot{ID: "snapshot-id"}
			osClient.EXPECT().CreateVolumeSnapshot(t.Context(), want).Return(expected, nil)
			got, rs := (volumesnapshotActuator{osClient: osClient, k8sClient: k8sClient}).CreateResource(t.Context(), obj)
			if rs.GetError() != nil || got != expected {
				t.Fatalf("CreateResource = %v, %v", got, rs.GetError())
			}
		})
	}
}

func TestCreateResourceErrors(t *testing.T) {
	for _, code := range []int{400, 409, 500, 501, 503} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			obj, volume, k8sClient := snapshotTestObjects(t, true)
			volume.Finalizers = []string{finalizer}
			if err := k8sClient.Update(t.Context(), volume); err != nil {
				t.Fatal(err)
			}
			osClient := mock.NewMockVolumeSnapshotClient(gomock.NewController(t))
			apiErr := gophercloud.ErrUnexpectedResponseCode{Actual: code}
			osClient.EXPECT().CreateVolumeSnapshot(t.Context(), gomock.Any()).Return(nil, apiErr)
			got, rs := (volumesnapshotActuator{osClient: osClient, k8sClient: k8sClient}).CreateResource(t.Context(), obj)
			var terminal *orcerrors.TerminalError
			if got != nil || rs.GetError() == nil || errors.As(rs.GetError(), &terminal) != (code == 409 || code == 501) {
				t.Fatalf("unexpected create result: %v, %v", got, rs.GetError())
			}
		})
	}
}

func TestSnapshotDependenciesNotReady(t *testing.T) {
	for _, missing := range []bool{false, true} {
		obj, volume, k8sClient := snapshotTestObjects(t, false)
		if missing {
			if err := k8sClient.Delete(t.Context(), volume); err != nil {
				t.Fatal(err)
			}
		}
		actuator := volumesnapshotActuator{osClient: mock.NewMockVolumeSnapshotClient(gomock.NewController(t)), k8sClient: k8sClient}
		if seq, ok := actuator.ListOSResourcesForAdoption(t.Context(), obj); ok || seq != nil {
			t.Fatal("adoption should wait for volume")
		}
		if seq, rs := actuator.ListOSResourcesForImport(t.Context(), obj, filterT{VolumeRef: ptr.To(orcv1alpha1.KubernetesNameRef("volume"))}); seq != nil {
			t.Fatal("import should wait")
		} else if wait, _ := rs.NeedsReschedule(); !wait {
			t.Fatal("import should reschedule")
		}
		if got, rs := actuator.CreateResource(t.Context(), obj); got != nil {
			t.Fatal("creation should wait")
		} else if wait, _ := rs.NeedsReschedule(); !wait {
			t.Fatal("creation should reschedule")
		}
	}
}

func TestSnapshotLists(t *testing.T) {
	for _, adoption := range []bool{false, true} {
		for _, withVolume := range []bool{false, true} {
			if adoption && !withVolume {
				continue
			}
			obj, volume, k8sClient := snapshotTestObjects(t, true)
			osClient := mock.NewMockVolumeSnapshotClient(gomock.NewController(t))
			actuator := volumesnapshotActuator{osClient: osClient, k8sClient: k8sClient}
			obj.Spec.Resource.Description = ptr.To("wanted")
			filter := filterT{Name: ptr.To(orcv1alpha1.OpenStackName(obj.Name)), Description: ptr.To("wanted")}
			wantOpts := snapshots.ListOpts{Name: obj.Name}
			if withVolume {
				filter.VolumeRef = ptr.To(orcv1alpha1.KubernetesNameRef(volume.Name))
				wantOpts.VolumeID = "volume-id"
			}
			listErr := errors.New("list failed")
			seq := iter.Seq2[*snapshots.Snapshot, error](func(yield func(*snapshots.Snapshot, error) bool) {
				for _, candidate := range []*snapshots.Snapshot{{ID: "wrong", Description: "other"}, {ID: "match", Description: "wanted"}} {
					if !yield(candidate, nil) {
						return
					}
				}
				yield(nil, listErr)
			})
			osClient.EXPECT().ListVolumeSnapshots(t.Context(), wantOpts).Return(seq)
			var gotSeq iter.Seq2[*snapshots.Snapshot, error]
			if adoption {
				var ok bool
				gotSeq, ok = actuator.ListOSResourcesForAdoption(t.Context(), obj)
				if !ok {
					t.Fatal("expected adoption")
				}
			} else {
				var rsErr error
				seq, rs := actuator.ListOSResourcesForImport(t.Context(), obj, filter)
				gotSeq, rsErr = seq, rs.GetError()
				if rsErr != nil {
					t.Fatal(rsErr)
				}
			}
			var ids []string
			var gotErr error
			for item, err := range gotSeq {
				if err != nil {
					gotErr = err
				} else {
					ids = append(ids, item.ID)
				}
			}
			if !slices.Equal(ids, []string{"match"}) || !errors.Is(gotErr, listErr) {
				t.Fatalf("list = %v, %v", ids, gotErr)
			}
			current := &orcv1alpha1.Volume{}
			if err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(volume), current); err != nil {
				t.Fatal(err)
			}
			if len(current.Finalizers) != 0 {
				t.Fatalf("read-only lookup added finalizers: %v", current.Finalizers)
			}
		}
	}
}

func TestSnapshotAdoptionMetadata(t *testing.T) {
	obj, volume, k8sClient := snapshotTestObjects(t, true)
	obj.Spec.Resource.Metadata = []orcv1alpha1.VolumeMetadata{{Name: "key", Value: "value"}, {Name: "empty", Value: ""}}
	candidates := []*snapshots.Snapshot{
		{ID: "no metadata"},
		{ID: "missing empty", Metadata: map[string]string{"key": "value"}},
		{ID: "wrong value", Metadata: map[string]string{"key": "other", "empty": ""}},
		{ID: "exact", Metadata: map[string]string{"key": "value", "empty": ""}},
		{ID: "extra", Metadata: map[string]string{"key": "value", "empty": "", "extra": "allowed"}},
	}
	seq := iter.Seq2[*snapshots.Snapshot, error](func(yield func(*snapshots.Snapshot, error) bool) {
		for _, candidate := range candidates {
			if !yield(candidate, nil) {
				return
			}
		}
	})
	osClient := mock.NewMockVolumeSnapshotClient(gomock.NewController(t))
	osClient.EXPECT().ListVolumeSnapshots(t.Context(), snapshots.ListOpts{Name: obj.Name, VolumeID: "volume-id"}).Return(seq)
	got, ok := (volumesnapshotActuator{osClient: osClient, k8sClient: k8sClient}).ListOSResourcesForAdoption(t.Context(), obj)
	if !ok {
		t.Fatal("expected adoption")
	}
	var ids []string
	for item, err := range got {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, item.ID)
	}
	if !slices.Equal(ids, []string{"exact", "extra"}) {
		t.Fatalf("metadata matches = %v", ids)
	}
	current := &orcv1alpha1.Volume{}
	if err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(volume), current); err != nil {
		t.Fatal(err)
	}
	if len(current.Finalizers) != 0 {
		t.Fatalf("adoption added finalizers: %v", current.Finalizers)
	}
}

func TestSnapshotImportWithoutOptionalFilters(t *testing.T) {
	obj, _, k8sClient := snapshotTestObjects(t, true)
	osClient := mock.NewMockVolumeSnapshotClient(gomock.NewController(t))
	seq := iter.Seq2[*snapshots.Snapshot, error](func(yield func(*snapshots.Snapshot, error) bool) {
		yield(&snapshots.Snapshot{ID: "any", Description: "any"}, nil)
	})
	osClient.EXPECT().ListVolumeSnapshots(t.Context(), snapshots.ListOpts{}).Return(seq)
	got, rs := (volumesnapshotActuator{osClient: osClient, k8sClient: k8sClient}).ListOSResourcesForImport(t.Context(), obj, filterT{})
	if rs.GetError() != nil {
		t.Fatal(rs.GetError())
	}
	count := 0
	for _, err := range got {
		if err != nil {
			t.Fatal(err)
		}
		count++
	}
	if count != 1 {
		t.Fatalf("got %d candidates", count)
	}
}

func TestSnapshotGetAndDelete(t *testing.T) {
	osClient := mock.NewMockVolumeSnapshotClient(gomock.NewController(t))
	actuator := volumesnapshotActuator{osClient: osClient}
	expected := &snapshots.Snapshot{ID: "id", Status: "available"}
	osClient.EXPECT().GetVolumeSnapshot(t.Context(), "id").Return(expected, nil)
	got, rs := actuator.GetOSResourceByID(t.Context(), "id")
	if !reflect.DeepEqual(got, expected) || rs.GetError() != nil || actuator.GetResourceID(got) != "id" {
		t.Fatal("unexpected get result")
	}
	apiErr := errors.New("API unavailable")
	osClient.EXPECT().GetVolumeSnapshot(t.Context(), "missing").Return(nil, apiErr)
	_, rs = actuator.GetOSResourceByID(t.Context(), "missing")
	if !errors.Is(rs.GetError(), apiErr) {
		t.Fatal("get lost error")
	}
	for _, status := range []string{"deleting", "creating"} {
		rs = actuator.DeleteResource(t.Context(), nil, &snapshots.Snapshot{ID: "id", Status: status})
		if rs.GetRequeue() <= 0 || rs.GetError() != nil {
			t.Fatalf("deletion while %s must poll without error: %v", status, rs.GetError())
		}
	}
	rs = actuator.DeleteResource(t.Context(), nil, &snapshots.Snapshot{ID: "id", Status: "error_deleting"})
	var terminal *orcerrors.TerminalError
	if !errors.As(rs.GetError(), &terminal) || rs.GetRequeue() > 0 {
		t.Fatalf("error_deleting must be terminal: %v", rs.GetError())
	}
	for _, status := range []string{"available", "error"} {
		osClient.EXPECT().DeleteVolumeSnapshot(t.Context(), "id").Return(nil)
		if rs := actuator.DeleteResource(t.Context(), nil, &snapshots.Snapshot{ID: "id", Status: status}); rs.GetError() != nil {
			t.Fatal(rs.GetError())
		}
	}
	osClient.EXPECT().DeleteVolumeSnapshot(t.Context(), "id").Return(apiErr)
	if rs := actuator.DeleteResource(t.Context(), nil, expected); !errors.Is(rs.GetError(), apiErr) {
		t.Fatal("delete lost error")
	}
}
