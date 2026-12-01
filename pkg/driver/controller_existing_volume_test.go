package driver

import (
	"context"
	"testing"

	"github.com/fenio/tns-csi/pkg/metrics"
	"github.com/fenio/tns-csi/pkg/tnsapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// existingVolumeMock is a TrueNAS where the dataset for pvc-1 already exists with props
// and has a share at its mountpoint. It records whether any share or ACL was touched.
func existingVolumeMock(props map[string]string, touched *[]string) *MockAPIClientForSnapshots {
	const mountpoint = "/mnt/tank/pvc-1"
	return &MockAPIClientForSnapshots{
		GetDatasetPropertiesFunc: func(context.Context, string, []string) (map[string]string, error) {
			return props, nil
		},
		QueryNFSSharesFunc: func(context.Context, []interface{}) ([]tnsapi.NFSShare, error) {
			*touched = append(*touched, "query nfs share")
			return []tnsapi.NFSShare{{ID: 1, Path: mountpoint, Comment: "CSI Volume: pvc-1 | Capacity: 1073741824"}}, nil
		},
		QuerySMBShareFunc: func(context.Context, string) ([]tnsapi.SMBShare, error) {
			*touched = append(*touched, "query smb share")
			return []tnsapi.SMBShare{{ID: 2, Name: "pvc-1", Path: mountpoint, Comment: "CSI Volume: pvc-1 | Capacity: 1073741824"}}, nil
		},
		SetFilesystemACLFunc: func(_ context.Context, path string) error {
			*touched = append(*touched, "acl "+path)
			return nil
		},
		SetDatasetPropertiesFunc: func(context.Context, string, map[string]string) error {
			*touched = append(*touched, "set properties")
			return nil
		},
	}
}

// A dataset at the volume's path that carries no managed_by was not made by tns-csi: the
// existing-volume path must not complete it (SMB would grant everyone@ FULL_CONTROL on it).
func TestExistingShareVolumeRequiresManagedBy(t *testing.T) {
	dataset := &tnsapi.Dataset{ID: "tank/pvc-1", Name: "tank/pvc-1", Mountpoint: "/mnt/tank/pvc-1"}
	calls := map[string]func(*ControllerService) error{
		"nfs": func(s *ControllerService) error {
			_, _, err := s.handleExistingNFSVolume(context.Background(),
				&nfsVolumeParams{volumeName: "pvc-1", datasetName: dataset.ID, requestedCapacity: 1 << 30}, dataset,
				metrics.NewVolumeOperationTimer(metrics.ProtocolNFS, "create"))
			return err
		},
		"smb": func(s *ControllerService) error {
			_, _, err := s.handleExistingSMBVolume(context.Background(),
				&smbVolumeParams{volumeName: "pvc-1", datasetName: dataset.ID, requestedCapacity: 1 << 30}, dataset,
				metrics.NewVolumeOperationTimer(metrics.ProtocolSMB, "create"))
			return err
		},
	}
	for proto, call := range calls {
		t.Run(proto+"/unmarked", func(t *testing.T) {
			var touched []string
			s := NewControllerService(existingVolumeMock(map[string]string{}, &touched), NewNodeRegistry(), "")
			if err := call(s); status.Code(err) != codes.AlreadyExists {
				t.Fatalf("error = %v, want AlreadyExists", err)
			}
			if len(touched) != 0 {
				t.Errorf("touched %v, want the unmarked dataset left alone", touched)
			}
		})
		t.Run(proto+"/owned", func(t *testing.T) {
			var touched []string
			props := map[string]string{tnsapi.PropertyManagedBy: tnsapi.ManagedByValue, tnsapi.PropertyCSIVolumeName: "pvc-1"}
			s := NewControllerService(existingVolumeMock(props, &touched), NewNodeRegistry(), "")
			if err := call(s); err != nil {
				t.Fatalf("error = %v, want the owned volume returned", err)
			}
		})
	}
}

// A volume expanded and then re-created under the same name (deleteStrategy: retain with a
// fixed nameTemplate) is found through its dataset. Its size is the dataset's refquota: the
// share comment keeps the size from creation (#363).
func TestExistingShareVolumeCapacity(t *testing.T) {
	const gib = int64(1) << 30
	cases := []struct {
		refquota        any // the parsed refquota TrueNAS returns; nil when unset
		name            string
		required, limit int64
		wantCapacity    int64 // 0: want AlreadyExists
	}{
		{float64(2 * gib), "expanded, re-requested at the new size", 2 * gib, 0, 2 * gib},
		{float64(2 * gib), "expanded, requested at the old size", gib, 0, 2 * gib},
		{float64(2 * gib), "requested larger than it is", 4 * gib, 0, 0},
		{float64(2 * gib), "larger than the request's limit", gib, gib, 0},
		{nil, "no refquota falls back to the comment", gib, 0, gib},
		{nil, "no refquota, larger than the comment", 2 * gib, 0, 0},
	}
	props := map[string]string{tnsapi.PropertyManagedBy: tnsapi.ManagedByValue, tnsapi.PropertyCSIVolumeName: "pvc-1"}
	for _, tc := range cases {
		dataset := &tnsapi.Dataset{ID: "tank/pvc-1", Name: "tank/pvc-1", Mountpoint: "/mnt/tank/pvc-1",
			Refquota: map[string]interface{}{"parsed": tc.refquota}}
		for proto, call := range map[string]func(*ControllerService) (int64, error){
			"nfs": func(s *ControllerService) (int64, error) {
				resp, _, err := s.handleExistingNFSVolume(context.Background(),
					&nfsVolumeParams{volumeName: "pvc-1", datasetName: dataset.ID, requestedCapacity: tc.required, limitBytes: tc.limit},
					dataset, metrics.NewVolumeOperationTimer(metrics.ProtocolNFS, "create"))
				return resp.GetVolume().GetCapacityBytes(), err
			},
			"smb": func(s *ControllerService) (int64, error) {
				resp, _, err := s.handleExistingSMBVolume(context.Background(),
					&smbVolumeParams{volumeName: "pvc-1", datasetName: dataset.ID, requestedCapacity: tc.required, limitBytes: tc.limit},
					dataset, metrics.NewVolumeOperationTimer(metrics.ProtocolSMB, "create"))
				return resp.GetVolume().GetCapacityBytes(), err
			},
		} {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				var touched []string
				s := NewControllerService(existingVolumeMock(props, &touched), NewNodeRegistry(), "")
				got, err := call(s)
				if tc.wantCapacity == 0 {
					if status.Code(err) != codes.AlreadyExists {
						t.Fatalf("error = %v, want AlreadyExists", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("error = %v, want the existing volume", err)
				}
				if got != tc.wantCapacity {
					t.Errorf("capacity = %d, want %d", got, tc.wantCapacity)
				}
			})
		}
	}
}

func TestCapacityFits(t *testing.T) {
	cases := []struct {
		existing, required, limit int64
		want                      bool
	}{
		{10, 10, 0, true},
		{20, 10, 0, true},
		{5, 10, 0, false},
		{20, 10, 20, true},
		{30, 10, 20, false},
	}
	for _, tc := range cases {
		if got := capacityFits(tc.existing, tc.required, tc.limit); got != tc.want {
			t.Errorf("capacityFits(%d, %d, %d) = %v, want %v", tc.existing, tc.required, tc.limit, got, tc.want)
		}
	}
}

// Every protocol's expansion records the new size in tns-csi:capacity_bytes, which the
// capacity metric is rebuilt from after a controller restart (#363).
func TestExpandRecordsCapacityProperty(t *testing.T) {
	const newSize = int64(2) << 30
	expand := map[string]func(*ControllerService, *VolumeMetadata) error{
		"nfs": func(s *ControllerService, m *VolumeMetadata) error {
			_, err := s.expandNFSVolume(context.Background(), m, newSize)
			return err
		},
		"smb": func(s *ControllerService, m *VolumeMetadata) error {
			_, err := s.expandSMBVolume(context.Background(), m, newSize)
			return err
		},
		"iscsi": func(s *ControllerService, m *VolumeMetadata) error {
			_, err := s.expandISCSIVolume(context.Background(), m, newSize)
			return err
		},
		"nvmeof": func(s *ControllerService, m *VolumeMetadata) error {
			_, err := s.expandNVMeOFVolume(context.Background(), m, newSize)
			return err
		},
	}
	for proto, call := range expand {
		t.Run(proto, func(t *testing.T) {
			recorded := map[string]map[string]string{}
			mock := &MockAPIClientForSnapshots{
				UpdateDatasetFunc: func(_ context.Context, id string, _ tnsapi.DatasetUpdateParams) (*tnsapi.Dataset, error) {
					return &tnsapi.Dataset{ID: id}, nil
				},
				SetDatasetPropertiesFunc: func(_ context.Context, id string, p map[string]string) error {
					recorded[id] = p
					return nil
				},
			}
			s := NewControllerService(mock, NewNodeRegistry(), "")
			if err := call(s, &VolumeMetadata{Name: "pvc-1", DatasetID: "tank/pvc-1", DatasetName: "tank/pvc-1"}); err != nil {
				t.Fatalf("expand: %v", err)
			}
			if got := recorded["tank/pvc-1"][tnsapi.PropertyCapacityBytes]; got != "2147483648" {
				t.Errorf("%s = %q, want 2147483648 (recorded %v)", tnsapi.PropertyCapacityBytes, got, recorded)
			}
		})
	}
}
