// Package driver implements NVMe-oF-specific CSI controller operations.
package driver

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/fenio/tns-csi/pkg/metrics"
	"github.com/fenio/tns-csi/pkg/retry"
	"github.com/fenio/tns-csi/pkg/tnsapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

const (
	// NQN prefix for CSI-managed subsystems.
	// Format: nqn.2026-02.csi.tns:<volume-name>
	// Each volume gets its own subsystem with NSID=1 (independent subsystem architecture).
	defaultNQNPrefix = "nqn.2026-02.csi.tns"
)

// Common deletion errors.
var errSubsystemDeletionSkipped = errors.New("subsystem deletion skipped: namespace still exists")

// nvmeofVolumeParams holds validated parameters for NVMe-oF volume creation.
type nvmeofVolumeParams struct {
	zfsProps          *zfsZvolProperties
	encryption        *encryptionConfig
	deleteStrategy    string
	comment           string
	volumeName        string
	zvolName          string
	subsystemNQN      string
	queueSize         string
	nrIOQueues        string
	storageClass      string
	server            string
	pool              string
	parentDataset     string
	pvcName           string
	pvcNamespace      string
	requestedCapacity int64
	limitBytes        int64 // capacity_range.limit_bytes; 0 means no limit
	portID            int
	markAdoptable     bool
}

// zfsZvolProperties holds ZFS properties for ZVOL creation.
// These are parsed from StorageClass parameters with the "zfs." prefix.
type zfsZvolProperties struct {
	Compression  string
	Dedup        string
	Sync         string
	Copies       *int
	Readonly     string
	Sparse       *bool
	Volblocksize string
}

// generateNQN creates a unique NQN for a volume's dedicated subsystem.
// Format: nqn.2026-02.csi.tns:<volume-name>.
func generateNQN(nqnPrefix, volumeName string) string {
	return fmt.Sprintf("%s:%s", nqnPrefix, volumeName)
}

// parseZFSZvolProperties extracts ZFS properties for ZVOL creation from StorageClass parameters.
// Parameters with the "zfs." prefix are extracted and the prefix is removed.
// Values are normalized to uppercase as required by TrueNAS API.
// Example: "zfs.compression" -> "compression" = "LZ4".
func parseZFSZvolProperties(params map[string]string) *zfsZvolProperties {
	props := &zfsZvolProperties{}
	hasProps := false

	for key, value := range params {
		if !strings.HasPrefix(key, "zfs.") {
			continue
		}
		propName := strings.TrimPrefix(key, "zfs.")
		hasProps = true

		switch propName {
		case "compression":
			// TrueNAS API requires uppercase: ON, OFF, LZ4, GZIP, ZSTD, etc.
			props.Compression = strings.ToUpper(value)
		case "dedup":
			// TrueNAS API requires uppercase: ON, OFF, VERIFY
			props.Dedup = strings.ToUpper(value)
		case "sync":
			// TrueNAS API requires uppercase: STANDARD, ALWAYS, DISABLED
			props.Sync = strings.ToUpper(value)
		case "copies":
			if copies, err := strconv.Atoi(value); err == nil {
				props.Copies = &copies
			} else {
				klog.Warningf("Invalid zfs.copies value '%s': %v", value, err)
			}
		case "readonly":
			// TrueNAS API requires uppercase: ON, OFF
			props.Readonly = strings.ToUpper(value)
		case "sparse":
			sparse := strings.EqualFold(value, "true") || value == "1"
			props.Sparse = &sparse
		case "volblocksize":
			// Volblocksize can be like "16K" - normalize to uppercase
			props.Volblocksize = strings.ToUpper(value)
		default:
			klog.V(4).Infof("Unknown or unsupported ZFS ZVOL property: %s=%s (ignoring)", propName, value)
		}
	}

	if !hasProps {
		return nil
	}

	klog.V(4).Infof("Parsed ZFS ZVOL properties: compression=%s, dedup=%s, sync=%s, sparse=%v",
		props.Compression, props.Dedup, props.Sync, props.Sparse)
	return props
}

// validateNVMeOFParams validates and extracts NVMe-oF volume parameters from the request.
func validateNVMeOFParams(req *csi.CreateVolumeRequest) (*nvmeofVolumeParams, error) {
	params := req.GetParameters()

	pool := params["pool"]
	if pool == "" {
		return nil, status.Error(codes.InvalidArgument, "pool parameter is required for NVMe-oF volumes")
	}

	server := params["server"]
	if server == "" {
		return nil, status.Error(codes.InvalidArgument, "server parameter is required for NVMe-oF volumes")
	}

	parentDataset := resolveParentDataset(pool, params["parentDataset"])

	requestedCapacity := req.GetCapacityRange().GetRequiredBytes()
	if requestedCapacity == 0 {
		requestedCapacity = 1 * 1024 * 1024 * 1024 // Default 1GB
	}

	// Resolve volume name using templating (if configured in StorageClass)
	volumeName, err := ResolveVolumeName(params, req.GetName())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to resolve volume name: %v", err)
	}
	zvolName := fmt.Sprintf("%s/%s", parentDataset, volumeName)

	// Resolve dataset comment from commentTemplate (if configured in StorageClass)
	comment, err := ResolveComment(params, req.GetName())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to resolve comment template: %v", err)
	}

	// Generate unique NQN for this volume's dedicated subsystem
	nqnPrefix := params["subsystemNQN"]
	if nqnPrefix == "" {
		nqnPrefix = defaultNQNPrefix
	}
	subsystemNQN := generateNQN(nqnPrefix, volumeName)

	// Parse optional port ID from StorageClass parameters
	var portID int
	if portIDStr := params["portID"]; portIDStr != "" {
		var err error
		portID, err = strconv.Atoi(portIDStr)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid portID parameter: %v", err)
		}
	}

	// Parse ZFS properties from StorageClass parameters
	zfsProps := parseZFSZvolProperties(params)

	// Parse encryption config from StorageClass parameters and secrets
	encryption := parseEncryptionConfig(params, req.GetSecrets())

	// Parse deleteStrategy from StorageClass parameters (default: "delete")
	deleteStrategy := params["deleteStrategy"]
	if deleteStrategy == "" {
		deleteStrategy = tnsapi.DeleteStrategyDelete
	}

	// Parse markAdoptable from StorageClass parameters (default: false)
	markAdoptable := params["markAdoptable"] == VolumeContextValueTrue

	// Extract adoption metadata from CSI parameters
	pvcName := params["csi.storage.k8s.io/pvc/name"]
	pvcNamespace := params["csi.storage.k8s.io/pvc/namespace"]
	storageClass := params["csi.storage.k8s.io/sc/name"]

	return &nvmeofVolumeParams{
		pool:              pool,
		server:            server,
		parentDataset:     parentDataset,
		requestedCapacity: requestedCapacity,
		limitBytes:        req.GetCapacityRange().GetLimitBytes(),
		volumeName:        volumeName,
		zvolName:          zvolName,
		subsystemNQN:      subsystemNQN,
		portID:            portID,
		deleteStrategy:    deleteStrategy,
		markAdoptable:     markAdoptable,
		zfsProps:          zfsProps,
		encryption:        encryption,
		comment:           comment,
		pvcName:           pvcName,
		pvcNamespace:      pvcNamespace,
		storageClass:      storageClass,
		nrIOQueues:        params["nvmeof.nr-io-queues"],
		queueSize:         params["nvmeof.queue-size"],
	}, nil
}

// findExistingNVMeOFNamespace finds an existing namespace for a ZVOL in a subsystem.
func (s *ControllerService) findExistingNVMeOFNamespace(ctx context.Context, devicePath string, subsystemID int) (*tnsapi.NVMeOFNamespace, error) {
	namespaces, err := s.apiClient.QueryNVMeOFNamespaces(ctx, subsystemNamespacesFilter(subsystemID))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to query NVMe-oF namespaces: %v", err)
	}

	klog.V(4).Infof("Checking for existing namespace: device=%s, subsystem=%d, namespaces in subsystem=%d", devicePath, subsystemID, len(namespaces))

	// Log all namespaces for this subsystem to help diagnose NSID conflicts
	subsystemNamespaces := 0
	for _, ns := range namespaces {
		if ns.GetSubsystemID() == subsystemID {
			subsystemNamespaces++
			klog.V(5).Infof("Existing namespace in subsystem %d: ID=%d, NSID=%d, device=%s",
				subsystemID, ns.ID, ns.NSID, ns.GetDevice())
		}
	}
	if subsystemNamespaces > 0 {
		klog.V(4).Infof("Found %d existing namespace(s) in subsystem %d", subsystemNamespaces, subsystemID)
	}

	// Find namespace matching this ZVOL in the target subsystem
	for i := range namespaces {
		ns := &namespaces[i]
		if ns.GetSubsystemID() == subsystemID && ns.GetDevice() == devicePath {
			return ns, nil
		}
	}

	return nil, nil //nolint:nilnil // nil, nil indicates "not found" - callers check for nil namespace
}

// injectQueueParams adds optional NVMe-oF queue tuning parameters into the volume context.
// These are passed from StorageClass parameters to the node plugin via volumeContext so the
// node can apply --nr-io-queues and --queue-size when running nvme connect.
func injectQueueParams(volumeContext map[string]string, nrIOQueues, queueSize string) {
	if nrIOQueues != "" {
		volumeContext["nvmeof.nr-io-queues"] = nrIOQueues
	}
	if queueSize != "" {
		volumeContext["nvmeof.queue-size"] = queueSize
	}
}

// buildNVMeOFVolumeResponse builds the CreateVolumeResponse for an NVMe-oF volume.
// With independent subsystem architecture, NSID is always 1.
// The nqn parameter should be the NQN returned by TrueNAS (subsystem.NQN), which may differ
// from what we requested. TrueNAS generates its own NQN with a different prefix.
func buildNVMeOFVolumeResponse(volumeName, server, nqn string, zvol *tnsapi.Dataset, subsystem *tnsapi.NVMeOFSubsystem, namespace *tnsapi.NVMeOFNamespace, capacity int64) *csi.CreateVolumeResponse {
	meta := VolumeMetadata{
		Name:              volumeName,
		Protocol:          ProtocolNVMeOF,
		DatasetID:         zvol.ID,
		DatasetName:       zvol.Name,
		Server:            server,
		NVMeOFSubsystemID: subsystem.ID,
		NVMeOFNamespaceID: namespace.ID,
		NVMeOFNQN:         nqn, // Use the NQN from TrueNAS (subsystem.NQN), not what we requested
	}

	// Volume ID is the full dataset path for O(1) lookups (e.g., "pool/parent/pvc-xxx")
	volumeID := zvol.ID

	// Build volume context with all necessary metadata
	volumeContext := buildVolumeContext(meta)
	// NSID is always 1 with independent subsystem architecture
	volumeContext[VolumeContextKeyNSID] = "1"
	volumeContext[VolumeContextKeyExpectedCapacity] = strconv.FormatInt(capacity, 10)

	// Record volume capacity metric
	metrics.SetVolumeCapacity(volumeID, metrics.ProtocolNVMeOF, capacity)

	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      volumeID,
			CapacityBytes: capacity,
			VolumeContext: volumeContext,
		},
	}
}

// handleExistingNVMeOFVolume handles the case when a ZVOL already exists (idempotency).
func (s *ControllerService) handleExistingNVMeOFVolume(ctx context.Context, params *nvmeofVolumeParams, existingZvol *tnsapi.Dataset, timer *metrics.OperationTimer) (*csi.CreateVolumeResponse, bool, error) {
	klog.V(4).Infof("ZVOL %s already exists (ID: %s), checking idempotency", params.zvolName, existingZvol.ID)

	// Extract existing ZVOL capacity
	existingCapacity := getZvolCapacity(existingZvol)
	if existingCapacity > 0 {
		klog.V(4).Infof("Existing ZVOL capacity: %d bytes, requested: %d bytes", existingCapacity, params.requestedCapacity)

		if !capacityFits(existingCapacity, params.requestedCapacity, params.limitBytes) {
			timer.ObserveError()
			return nil, false, status.Errorf(codes.AlreadyExists,
				"Volume '%s' already exists with different capacity: existing=%d bytes, requested=%d bytes",
				params.volumeName, existingCapacity, params.requestedCapacity)
		}
	} else {
		// If we can't determine capacity, assume compatible (backward compatibility)
		klog.Warningf("Could not determine capacity for existing ZVOL %s, assuming compatible", params.zvolName)
		existingCapacity = params.requestedCapacity
	}

	// Check if subsystem exists for this volume
	klog.V(4).Infof("Checking for existing subsystem with NQN: %s", params.subsystemNQN)
	subsystem, err := s.apiClient.NVMeOFSubsystemByNQN(ctx, params.subsystemNQN)
	if err != nil {
		// NQN lookup failed — try property-based fallback (handles NQN prefix changes across clusters)
		klog.V(4).Infof("Subsystem not found by computed NQN %s, trying property-based fallback", params.subsystemNQN)
		storedProps, propErr := s.apiClient.GetDatasetProperties(ctx, existingZvol.ID, []string{
			tnsapi.PropertyNVMeSubsystemNQN,
			tnsapi.PropertyNVMeSubsystemID,
			tnsapi.PropertyNVMeNamespaceID,
		})
		if propErr == nil {
			storedNQN := storedProps[tnsapi.PropertyNVMeSubsystemNQN]
			if storedNQN != "" && storedNQN != params.subsystemNQN {
				klog.Infof("NQN mismatch: computed=%s, stored=%s — looking up subsystem by stored NQN", params.subsystemNQN, storedNQN)
				subsystem, err = s.apiClient.NVMeOFSubsystemByNQN(ctx, storedNQN)
			}
		}
		if err != nil {
			// Subsystem still not found - this could mean partial creation, continue to create it
			klog.V(4).Infof("Subsystem not found for existing ZVOL (including property fallback), will create: %v", err)
			return nil, false, nil
		}
	}

	// Check if namespace already exists for this ZVOL
	devicePath := "zvol/" + params.zvolName
	namespace, err := s.findExistingNVMeOFNamespace(ctx, devicePath, subsystem.ID)
	if err != nil {
		timer.ObserveError()
		return nil, false, err
	}

	if namespace != nil {
		// Volume already exists with namespace - return existing volume
		klog.V(4).Infof("NVMe-oF volume already exists (namespace ID: %d, NSID: %d), returning existing volume",
			namespace.ID, namespace.NSID)

		// Ensure properties are set (handles retry after context expired during property-setting)
		s.ensureNVMeOFProperties(ctx, existingZvol.ID, params, subsystem, namespace)

		// Use subsystem.NQN (what TrueNAS actually has) not params.subsystemNQN (what we would request)
		resp := buildNVMeOFVolumeResponse(params.volumeName, params.server, subsystem.NQN, existingZvol, subsystem, namespace, existingCapacity)
		injectQueueParams(resp.Volume.VolumeContext, params.nrIOQueues, params.queueSize)
		timer.ObserveSuccess()
		return resp, true, nil
	}

	// ZVOL exists but no namespace - continue with namespace creation
	return nil, false, nil
}

// ensureNVMeOFProperties checks if ZFS properties are set on the ZVOL and sets them if missing.
// This handles the case where a ZVOL was created but context expired before properties were set.
func (s *ControllerService) ensureNVMeOFProperties(ctx context.Context, zvolID string, params *nvmeofVolumeParams, subsystem *tnsapi.NVMeOFSubsystem, namespace *tnsapi.NVMeOFNamespace) {
	// Key on the presentation IDs, not managed_by: ownership properties are written by the
	// create call itself, so managed_by being set says nothing about whether these were.
	recoveryKeys := []string{tnsapi.PropertyNVMeSubsystemID, tnsapi.PropertyNVMeNamespaceID}
	existing, err := s.apiClient.GetDatasetProperties(ctx, zvolID, recoveryKeys)
	if err != nil {
		klog.Warningf("Failed to check properties on ZVOL %s: %v (skipping property recovery)", zvolID, err)
		return
	}
	if presentationPropertiesRecorded(existing, recoveryKeys) {
		return // Properties already set
	}

	klog.Infof("Recovering missing ZFS properties on ZVOL %s (orphaned from interrupted creation)", zvolID)
	props := tnsapi.NVMeOFVolumePropertiesV1(tnsapi.NVMeOFVolumeParams{
		VolumeID:       params.volumeName,
		CapacityBytes:  params.requestedCapacity,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		DeleteStrategy: params.deleteStrategy,
		SubsystemID:    subsystem.ID,
		NamespaceID:    namespace.ID,
		SubsystemNQN:   subsystem.NQN,
		PVCName:        params.pvcName,
		PVCNamespace:   params.pvcNamespace,
		StorageClass:   params.storageClass,
		Adoptable:      params.markAdoptable,
		ClusterID:      s.clusterID,
	})
	if err := s.apiClient.SetDatasetProperties(ctx, zvolID, props); err != nil {
		klog.Warningf("Failed to recover ZFS properties on ZVOL %s: %v (volume will still work)", zvolID, err)
	} else {
		klog.Infof("Successfully recovered ZFS properties on ZVOL %s", zvolID)
	}
}

// getZvolCapacity extracts the capacity from a ZVOL dataset's volsize property.
// Returns the capacity in bytes, or 0 if not found/parseable.
func getZvolCapacity(dataset *tnsapi.Dataset) int64 {
	if dataset == nil {
		return 0
	}
	return parsedBytes(dataset.Volsize)
}

// getFilesystemCapacity returns an NFS or SMB dataset's size, its refquota, or 0 when
// unset (TrueNAS reports "none" as a null parsed value).
func getFilesystemCapacity(dataset *tnsapi.Dataset) int64 {
	if dataset == nil {
		return 0
	}
	return parsedBytes(dataset.Refquota)
}

// parsedBytes reads the integer "parsed" field of a TrueNAS size property, or 0.
func parsedBytes(prop map[string]interface{}) int64 {
	switch v := prop["parsed"].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case nil:
		return 0
	default:
		klog.Warningf("Unexpected parsed size type %T in %+v", v, prop)
		return 0
	}
}

// capacityFits reports whether an existing volume satisfies a CreateVolume capacity range.
// The CSI spec asks for AlreadyExists only when it does not: a volume that has grown since
// (expanded, then re-created under the same name) is still the volume the caller asked for.
func capacityFits(existing, required, limit int64) bool {
	return existing >= required && (limit == 0 || existing <= limit)
}

func (s *ControllerService) createNVMeOFVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	timer := metrics.NewVolumeOperationTimer(metrics.ProtocolNVMeOF, "create")
	klog.V(4).Info("Creating NVMe-oF volume (independent subsystem architecture)")

	// Validate and extract parameters
	params, err := validateNVMeOFParams(req)
	if err != nil {
		timer.ObserveError()
		return nil, err
	}

	klog.V(4).Infof("Creating NVMe-oF volume: %s with size: %d bytes, NQN: %s",
		params.volumeName, params.requestedCapacity, params.subsystemNQN)

	// Check if ZVOL already exists (idempotency)
	existingZvols, err := s.queryExactDataset(ctx, params.zvolName)
	if err != nil {
		timer.ObserveError()
		return nil, status.Errorf(codes.Internal, "Failed to query existing ZVOLs: %v", err)
	}

	// Handle existing ZVOL (idempotency check)
	if len(existingZvols) > 0 {
		resp, done, handleErr := s.handleExistingNVMeOFVolume(ctx, params, &existingZvols[0], timer)
		if handleErr != nil {
			return nil, handleErr
		}
		if done {
			return resp, nil
		}
		// If not done, ZVOL exists but no subsystem/namespace - continue with creation
	}

	// Step 1: Create ZVOL
	zvol, zvolIsNew, err := s.getOrCreateZVOL(ctx, params, existingZvols, timer)
	if err != nil {
		return nil, err
	}

	// Steps 2-4 each reuse an object an interrupted earlier attempt already created, so a
	// retry resumes where that attempt stopped. Cleanup only removes what THIS call created.
	created := nvmeofCreated{zvol: zvolIsNew}

	// Step 2: Get or create the dedicated subsystem for this volume
	subsystem, subsystemIsNew, err := s.getOrCreateNVMeOFSubsystem(ctx, params.subsystemNQN, params.zvolName, timer)
	if err != nil {
		klog.Errorf("Failed to create subsystem, cleaning up: %v", err)
		s.cleanupNVMeOFCreate(ctx, created, zvol.ID, 0, 0)
		return nil, err
	}
	if subsystemIsNew {
		created.subsystemID = subsystem.ID
	}

	// Step 3: Bind subsystem to port (if portID specified or use first available port)
	portID, portIsNew, err := s.ensureNVMeOFPortBinding(ctx, subsystem.ID, subsystemIsNew, params.portID, timer)
	if err != nil {
		klog.Errorf("Failed to bind subsystem to port, cleaning up: %v", err)
		s.cleanupNVMeOFCreate(ctx, created, zvol.ID, subsystem.ID, 0)
		return nil, err
	}
	created.portBound = portIsNew

	// Step 4: Create NVMe-oF namespace (NSID 1 in this volume's own subsystem)
	namespace, namespaceIsNew, err := s.getOrCreateNVMeOFNamespace(ctx, zvol, subsystem, subsystemIsNew, timer)
	if err != nil {
		klog.Errorf("Failed to create namespace, cleaning up: %v", err)
		s.cleanupNVMeOFCreate(ctx, created, zvol.ID, subsystem.ID, portID)
		return nil, err
	}
	if namespaceIsNew {
		waitForNVMeOFNamespaceInit()
	}

	// Step 5: Store ZFS user properties for metadata tracking and ownership verification (Schema v1)
	props := tnsapi.NVMeOFVolumePropertiesV1(tnsapi.NVMeOFVolumeParams{
		VolumeID:       params.volumeName,
		CapacityBytes:  params.requestedCapacity,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		DeleteStrategy: params.deleteStrategy,
		SubsystemID:    subsystem.ID,
		NamespaceID:    namespace.ID,
		SubsystemNQN:   subsystem.NQN,
		PVCName:        params.pvcName,
		PVCNamespace:   params.pvcNamespace,
		StorageClass:   params.storageClass,
		Adoptable:      params.markAdoptable,
		ClusterID:      s.clusterID,
	})
	if err := s.apiClient.SetDatasetProperties(ctx, zvol.ID, props); err != nil {
		// Non-fatal: volume works without properties, but deletion safety is reduced
		klog.Warningf("Failed to set ZFS properties on ZVOL %s: %v (volume will still work)", zvol.ID, err)
	} else {
		klog.V(4).Infof("Set ZFS properties on ZVOL %s: %v", zvol.ID, props)
	}

	// Build and return response
	// Use subsystem.NQN (what TrueNAS actually created) not params.subsystemNQN (what we requested)
	// TrueNAS may assign a different NQN prefix than what we requested
	resp := buildNVMeOFVolumeResponse(params.volumeName, params.server, subsystem.NQN, zvol, subsystem, namespace, params.requestedCapacity)
	injectQueueParams(resp.Volume.VolumeContext, params.nrIOQueues, params.queueSize)

	klog.Infof("Created NVMe-oF volume: %s (subsystem: %s, NSID: 1)", params.volumeName, subsystem.NQN)
	timer.ObserveSuccess()
	return resp, nil
}

// nvmeofCreated records which objects the current CreateVolume call created itself (zero
// values = not created here), so a failure never deletes objects it reused.
type nvmeofCreated struct {
	subsystemID int
	zvol        bool
	portBound   bool
}

// cleanupNVMeOFCreate deletes, in reverse order, only the objects this call created.
// subsystemID and portID name the subsystem and port in use; the port unbind needs them
// even when the subsystem itself was reused. A reused ZVOL may hold data and reused
// presentation objects belong to an earlier attempt that the next retry picks up again.
func (s *ControllerService) cleanupNVMeOFCreate(ctx context.Context, created nvmeofCreated, zvolID string, subsystemID, portID int) {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	// Unbind before deleting the subsystem: TrueNAS may refuse to delete a bound subsystem.
	switch {
	case created.subsystemID != 0:
		// The subsystem is ours, so drop every binding, including one a bind that timed
		// out on our side may still have made.
		s.unbindNVMeOFSubsystemFromPort(ctx, created.subsystemID, 0)
	case created.portBound:
		s.unbindNVMeOFSubsystemFromPort(ctx, subsystemID, portID)
	}
	if created.subsystemID != 0 {
		if err := s.apiClient.DeleteNVMeOFSubsystem(ctx, created.subsystemID); err != nil {
			klog.Errorf("Failed to cleanup NVMe-oF subsystem: %v", err)
		}
	}
	if !created.zvol {
		klog.Warningf("Skipping ZVOL cleanup — volume was pre-existing")
		return
	}
	if err := s.apiClient.DeleteDataset(ctx, zvolID); err != nil {
		klog.Errorf("Failed to cleanup ZVOL: %v", err)
	}
}

// unbindNVMeOFSubsystemFromPort removes the subsystem's binding to portID, or all of its
// bindings when portID is 0 (best effort).
func (s *ControllerService) unbindNVMeOFSubsystemFromPort(ctx context.Context, subsystemID, portID int) {
	bindings, err := s.apiClient.QuerySubsystemPortBindings(ctx, subsystemID)
	if err != nil {
		klog.Errorf("Failed to query port bindings of subsystem %d for cleanup: %v", subsystemID, err)
		return
	}
	for _, b := range bindings {
		if portID != 0 && b.GetPortID() != portID {
			continue
		}
		if err := s.apiClient.RemoveSubsystemFromPort(ctx, b.ID); err != nil {
			klog.Errorf("Failed to cleanup binding %d of subsystem %d: %v", b.ID, subsystemID, err)
		}
	}
}

// waitForNVMeOFNamespaceInit gives the TrueNAS NVMe-oF target time to initialize a new
// namespace. Without this delay, the node may connect before the namespace is ready,
// resulting in a device that reports zero size.
func waitForNVMeOFNamespaceInit() {
	const namespaceInitDelay = 3 * time.Second
	klog.V(4).Infof("Waiting %v for NVMe-oF namespace to be fully initialized", namespaceInitDelay)
	time.Sleep(namespaceInitDelay)
}

// findNVMeOFSubsystem looks a subsystem up by its exact (short) NQN.
func (s *ControllerService) findNVMeOFSubsystem(ctx context.Context, nqn string) (*tnsapi.NVMeOFSubsystem, bool, error) {
	subsystems, err := s.apiClient.QueryNVMeOFSubsystem(ctx, nqn)
	if err != nil {
		return nil, false, err
	}
	switch len(subsystems) {
	case 0:
		return nil, false, nil
	case 1:
		return &subsystems[0], true, nil
	default:
		return nil, false, fmt.Errorf("%w: NQN %s (expected 1, found %d)", tnsapi.ErrMultipleSubsystems, nqn, len(subsystems))
	}
}

// getOrCreateNVMeOFSubsystem returns the volume's dedicated subsystem, creating it only if
// it does not exist yet. Returns (subsystem, isNewlyCreated, error).
func (s *ControllerService) getOrCreateNVMeOFSubsystem(ctx context.Context, nqn, zvolName string, timer *metrics.OperationTimer) (*tnsapi.NVMeOFSubsystem, bool, error) {
	existing, found, err := s.findNVMeOFSubsystem(ctx, nqn)
	if err != nil {
		timer.ObserveError()
		return nil, false, status.Errorf(codes.Internal, "Failed to look up NVMe-oF subsystem '%s': %v", nqn, err)
	}
	if found {
		klog.Infof("Reusing NVMe-oF subsystem %d (%s) for ZVOL %s (left by an earlier attempt)", existing.ID, existing.NQN, zvolName)
		return existing, false, nil
	}

	klog.V(4).Infof("Creating dedicated NVMe-oF subsystem: %s", nqn)
	subsystem, err := s.apiClient.CreateNVMeOFSubsystem(ctx, tnsapi.NVMeOFSubsystemCreateParams{
		Name:         nqn,
		Subnqn:       nqn,
		AllowAnyHost: true, // Allow any initiator to connect
	})
	if tnsapi.IsAlreadyExists(err) {
		// It appeared between the lookup and the create, so it is this volume's subsystem.
		if existing, found, lookupErr := s.findNVMeOFSubsystem(ctx, nqn); lookupErr == nil && found {
			klog.Infof("NVMe-oF subsystem %s already exists, reusing it (ID: %d)", nqn, existing.ID)
			return existing, false, nil
		}
	}
	if err != nil {
		timer.ObserveError()
		return nil, false, status.Errorf(codes.Internal, "Failed to create NVMe-oF subsystem '%s' for ZVOL %s: %v", nqn, zvolName, err)
	}

	klog.V(4).Infof("Created NVMe-oF subsystem: ID=%d, Name=%s, NQN=%s", subsystem.ID, subsystem.Name, subsystem.NQN)
	return subsystem, true, nil
}

// ensureNVMeOFPortBinding makes sure the subsystem is bound to a port (portID, or any port
// when portID is 0). A subsystem this call just created cannot be bound yet, so the
// binding lookup is skipped for it. isNewlyBound is true only when this call bound it.
func (s *ControllerService) ensureNVMeOFPortBinding(ctx context.Context, subsystemID int, subsystemIsNew bool, portID int, timer *metrics.OperationTimer) (boundPortID int, isNewlyBound bool, err error) {
	if !subsystemIsNew {
		var bindings []tnsapi.NVMeOFPortSubsystem
		bindings, err = s.apiClient.QuerySubsystemPortBindings(ctx, subsystemID)
		if err != nil {
			timer.ObserveError()
			return 0, false, status.Errorf(codes.Internal, "Failed to query port bindings of subsystem %d: %v", subsystemID, err)
		}
		for _, b := range bindings {
			if portID == 0 || b.GetPortID() == portID {
				klog.Infof("Subsystem %d is already bound to port %d (left by an earlier attempt)", subsystemID, b.GetPortID())
				return b.GetPortID(), false, nil
			}
		}
	}

	boundPortID, err = s.resolveNVMeOFPort(ctx, portID, timer)
	if err != nil {
		return 0, false, err
	}
	klog.Infof("Binding subsystem %d to port %d", subsystemID, boundPortID)
	if err = s.apiClient.AddSubsystemToPort(ctx, subsystemID, boundPortID); err != nil {
		if tnsapi.IsAlreadyExists(err) {
			klog.Infof("Subsystem %d is already bound to port %d", subsystemID, boundPortID)
			return boundPortID, false, nil
		}
		timer.ObserveError()
		return 0, false, status.Errorf(codes.Internal, "Failed to bind subsystem (ID: %d) to port %d: %v", subsystemID, boundPortID, err)
	}

	klog.Infof("Successfully bound subsystem %d to port %d", subsystemID, boundPortID)
	return boundPortID, true, nil
}

// resolveNVMeOFPort returns portID, or the first configured port when portID is 0.
func (s *ControllerService) resolveNVMeOFPort(ctx context.Context, portID int, timer *metrics.OperationTimer) (int, error) {
	if portID != 0 {
		return portID, nil
	}
	ports, err := s.apiClient.QueryNVMeOFPorts(ctx)
	if err != nil {
		timer.ObserveError()
		return 0, status.Errorf(codes.Internal, "Failed to query NVMe-oF ports: %v", err)
	}
	if len(ports) == 0 {
		timer.ObserveError()
		return 0, status.Error(codes.FailedPrecondition,
			"No NVMe-oF ports configured. Create a port in TrueNAS (Shares > NVMe-oF Targets > Ports) first.")
	}
	klog.Infof("Using first available NVMe-oF port: ID=%d", ports[0].ID)
	return ports[0].ID, nil
}

// bindSubsystemToPort binds a subsystem to an NVMe-oF port.
// If portID is 0, it uses the first available port.
func (s *ControllerService) bindSubsystemToPort(ctx context.Context, subsystemID, portID int, timer *metrics.OperationTimer) error {
	portID, err := s.resolveNVMeOFPort(ctx, portID, timer)
	if err != nil {
		return err
	}

	klog.Infof("Binding subsystem %d to port %d", subsystemID, portID)
	if err := s.apiClient.AddSubsystemToPort(ctx, subsystemID, portID); err != nil {
		timer.ObserveError()
		return status.Errorf(codes.Internal, "Failed to bind subsystem (ID: %d) to port %d: %v", subsystemID, portID, err)
	}

	klog.Infof("Successfully bound subsystem %d to port %d", subsystemID, portID)
	return nil
}

// getOrCreateZVOL gets an existing ZVOL or creates a new one.
// Returns (zvol, isNewlyCreated, error). isNewlyCreated is true only when the ZVOL was created
// by this call — callers use this to guard cleanup (never delete pre-existing volumes on failure).
func (s *ControllerService) getOrCreateZVOL(ctx context.Context, params *nvmeofVolumeParams, existingZvols []tnsapi.Dataset, timer *metrics.OperationTimer) (*tnsapi.Dataset, bool, error) {
	if len(existingZvols) > 0 {
		zvol := &existingZvols[0]
		klog.V(4).Infof("Using existing ZVOL: %s (ID: %s)", zvol.Name, zvol.ID)
		return zvol, false, nil
	}

	// Build ZVOL creation parameters with ZFS properties
	createParams := tnsapi.ZvolCreateParams{
		Name:         params.zvolName,
		Type:         datasetTypeVolume,
		Volsize:      params.requestedCapacity,
		Volblocksize: "16K", // Default block size for NVMe-oF
		Comments:     params.comment,
	}

	// Apply ZFS properties if specified in StorageClass
	if params.zfsProps != nil {
		createParams.Compression = params.zfsProps.Compression
		createParams.Dedup = params.zfsProps.Dedup
		createParams.Sync = params.zfsProps.Sync
		createParams.Copies = params.zfsProps.Copies
		createParams.Readonly = params.zfsProps.Readonly
		createParams.Sparse = params.zfsProps.Sparse

		// Override default volblocksize if specified
		if params.zfsProps.Volblocksize != "" {
			createParams.Volblocksize = params.zfsProps.Volblocksize
		}

		klog.V(4).Infof("Creating ZVOL with ZFS properties: compression=%s, dedup=%s, sync=%s, sparse=%v, volblocksize=%s",
			createParams.Compression, createParams.Dedup, createParams.Sync, createParams.Sparse, createParams.Volblocksize)
	}

	// Apply encryption settings if specified in StorageClass
	if params.encryption != nil && params.encryption.Enabled { //nolint:dupl // Intentionally duplicated in NFS
		createParams.Encryption = true
		// Must disable inherit_encryption when enabling encryption
		inheritEncryption := false
		createParams.InheritEncryption = &inheritEncryption

		// Build encryption options
		encOpts := &tnsapi.EncryptionOptions{
			Algorithm: params.encryption.Algorithm,
		}

		// Determine key source (priority: passphrase > key > generateKey)
		switch {
		case params.encryption.Passphrase != "":
			encOpts.Passphrase = params.encryption.Passphrase
		case params.encryption.Key != "":
			encOpts.Key = params.encryption.Key
		case params.encryption.GenerateKey:
			encOpts.GenerateKey = true
		}

		createParams.EncryptionOptions = encOpts

		klog.V(4).Infof("Creating encrypted ZVOL with algorithm=%s, generateKey=%v, hasPassphrase=%v, hasKey=%v",
			params.encryption.Algorithm, params.encryption.GenerateKey,
			params.encryption.Passphrase != "", params.encryption.Key != "")
	}

	// Create new ZVOL
	// Ownership metadata goes in the create call itself, so the dataset can never exist
	// without it (a later non-fatal property write could fail and leak the volume).
	createParams.UserProperties = tnsapi.UserPropertyList(tnsapi.OwnershipPropertiesV1(
		params.volumeName, tnsapi.ProtocolNVMeOF, params.deleteStrategy, s.clusterID, params.requestedCapacity))
	zvol, err := s.apiClient.CreateZvol(ctx, createParams)
	if err != nil {
		timer.ObserveError()
		return nil, false, createVolumeError(fmt.Sprintf("Failed to create ZVOL %s (%d bytes)", params.zvolName, params.requestedCapacity), err)
	}

	klog.V(4).Infof("Created ZVOL: %s (ID: %s)", zvol.Name, zvol.ID)
	return zvol, true, nil
}

// getOrCreateNVMeOFNamespace returns the namespace exposing the ZVOL in the subsystem,
// creating it only if it does not exist yet. A subsystem this call just created has no
// namespaces, so the lookup is skipped for it. With independent subsystem architecture,
// NSID is always 1. Returns (namespace, isNewlyCreated, error).
func (s *ControllerService) getOrCreateNVMeOFNamespace(ctx context.Context, zvol *tnsapi.Dataset, subsystem *tnsapi.NVMeOFSubsystem, subsystemIsNew bool, timer *metrics.OperationTimer) (*tnsapi.NVMeOFNamespace, bool, error) {
	devicePath := "zvol/" + zvol.Name

	if !subsystemIsNew {
		existing, err := s.findExistingNVMeOFNamespace(ctx, devicePath, subsystem.ID)
		if err != nil {
			timer.ObserveError()
			return nil, false, err
		}
		if existing != nil {
			klog.Infof("Reusing NVMe-oF namespace %d for %s (left by an earlier attempt)", existing.ID, devicePath)
			return existing, false, nil
		}
	}

	klog.V(4).Infof("Creating NVMe-oF namespace for device: %s in subsystem %d (ZVOL ID: %s)", devicePath, subsystem.ID, zvol.ID)

	// With independent subsystem architecture, NSID is always 1 (first namespace in new subsystem)
	namespace, err := s.apiClient.CreateNVMeOFNamespace(ctx, tnsapi.NVMeOFNamespaceCreateParams{
		SubsysID:   subsystem.ID,
		DevicePath: devicePath,
		DeviceType: datasetTypeZVOL,
		NSID:       1, // Always NSID 1 with independent subsystems
	})
	if err != nil {
		timer.ObserveError()
		return nil, false, status.Errorf(codes.Internal, "Failed to create NVMe-oF namespace in subsystem '%s' (ID: %d) for ZVOL %s: %v", subsystem.NQN, subsystem.ID, zvol.Name, err)
	}

	klog.V(4).Infof("Created NVMe-oF namespace: ID=%d, NSID=%d, device=%s, subsystem=%d",
		namespace.ID, namespace.NSID, devicePath, subsystem.ID)
	return namespace, true, nil
}

// verifyNVMeOFOwnership verifies ownership of an NVMe-oF volume via ZFS properties.
// It returns an error if ownership verification fails, or nil if verification passes
// or properties are not available (for backward compatibility with older volumes).
// If verification passes, it may update meta with stored IDs from ZFS properties.
// Also returns the deleteStrategy from ZFS properties (defaults to "delete" if not found).
func (s *ControllerService) verifyNVMeOFOwnership(ctx context.Context, meta *VolumeMetadata) (string, error) {
	if meta.DatasetID == "" {
		return tnsapi.DeleteStrategyDelete, nil
	}

	ownership, err := s.readVolumeOwnership(ctx, meta,
		tnsapi.PropertyNVMeSubsystemID, tnsapi.PropertyNVMeNamespaceID, tnsapi.PropertyNVMeSubsystemNQN)
	if err != nil {
		return "", err
	}
	if ownership.notFound {
		// The ZVOL is already gone; keep going so an orphaned namespace/subsystem is still cleaned up.
		klog.V(4).Infof("ZVOL %s not found; proceeding with metadata-based cleanup", meta.DatasetID)
		return tnsapi.DeleteStrategyDelete, nil
	}

	// Use stored IDs if available (more reliable than metadata after TrueNAS restart)
	if parsedID := tnsapi.StringToInt(ownership.props[tnsapi.PropertyNVMeSubsystemID]); parsedID > 0 && parsedID != meta.NVMeOFSubsystemID {
		klog.Infof("Using stored subsystem ID %d instead of metadata ID %d", parsedID, meta.NVMeOFSubsystemID)
		meta.NVMeOFSubsystemID = parsedID
	}
	if parsedID := tnsapi.StringToInt(ownership.props[tnsapi.PropertyNVMeNamespaceID]); parsedID > 0 && parsedID != meta.NVMeOFNamespaceID {
		klog.Infof("Using stored namespace ID %d instead of metadata ID %d", parsedID, meta.NVMeOFNamespaceID)
		meta.NVMeOFNamespaceID = parsedID
	}

	klog.V(4).Infof("Ownership verified for ZVOL %s (volume: %s)", meta.DatasetID, meta.Name)
	return ownership.deleteStrategy, nil
}

// deleteNVMeOFVolume deletes an NVMe-oF volume.
// With independent subsystem architecture, this deletes the namespace, subsystem, and ZVOL.
// Uses best-effort cleanup: continues deleting resources even if earlier steps fail.
// This prevents orphaned resources on TrueNAS when partial failures occur.
// If deleteStrategy is "retain", the volume is kept but CSI returns success.
func (s *ControllerService) deleteNVMeOFVolume(ctx context.Context, meta *VolumeMetadata) (*csi.DeleteVolumeResponse, error) {
	timer := metrics.NewVolumeOperationTimer(metrics.ProtocolNVMeOF, verbDelete)
	klog.V(4).Infof("Deleting NVMe-oF volume: %s (dataset: %s, namespace ID: %d, subsystem ID: %d)",
		meta.Name, meta.DatasetName, meta.NVMeOFNamespaceID, meta.NVMeOFSubsystemID)

	// Step 0: Verify ownership via ZFS properties before deletion
	// This prevents accidental deletion of resources when TrueNAS reuses IDs
	// Also retrieves the deleteStrategy
	deleteStrategy, err := s.verifyNVMeOFOwnership(ctx, meta)
	if err != nil {
		timer.ObserveError()
		return nil, err
	}

	// Check if we should retain the volume instead of deleting
	if deleteStrategy == tnsapi.DeleteStrategyRetain {
		klog.Infof("Volume %s has deleteStrategy=retain, skipping actual deletion (ZVOL: %s, namespace ID: %d, subsystem ID: %d will be kept)",
			meta.Name, meta.DatasetID, meta.NVMeOFNamespaceID, meta.NVMeOFSubsystemID)
		// Return success per CSI spec - the PV is "deleted" from Kubernetes perspective
		// but the underlying storage is retained
		timer.ObserveSuccess()
		return &csi.DeleteVolumeResponse{}, nil
	}

	// Guard: block deletion if CSI-managed snapshots exist (prevents VolSync deadlock)
	if meta.DatasetID != "" {
		hasCSISnaps, err := s.datasetHasCSIManagedSnapshots(ctx, meta.DatasetID)
		if err != nil {
			// Hard-fail with Unavailable (triggers exponential backoff in CSI sidecars,
			// unlike FailedPrecondition which retries aggressively and floods the WebSocket)
			timer.ObserveError()
			return nil, status.Errorf(codes.Unavailable,
				"cannot verify snapshot state for %s: %v; will retry with backoff", meta.DatasetID, err)
		} else if hasCSISnaps {
			timer.ObserveError()
			return nil, status.Errorf(codes.FailedPrecondition,
				"dataset %s has CSI-managed snapshots; volume will be deleted after snapshots are removed", meta.DatasetID)
		}
	}

	// Step 1: Remove the NVMe-oF presentation (namespace, then subsystem) BEFORE the ZVOL.
	// The ZVOL carries the ownership properties a retried DeleteVolume uses to find this
	// volume; deleting it first meant a failed cleanup here was never retried and the
	// namespace/subsystem leaked. Any failure keeps the ZVOL so the next attempt can finish.
	var deletionErrors []error

	namespaceDeleted := false
	if err := s.deleteNVMeOFNamespace(ctx, meta); err != nil {
		klog.Errorf("Failed to delete namespace %d (ZVOL kept, will retry): %v", meta.NVMeOFNamespaceID, err)
		deletionErrors = append(deletionErrors, fmt.Errorf("namespace deletion failed: %w", err))
	} else {
		klog.V(4).Infof("Successfully deleted namespace %d", meta.NVMeOFNamespaceID)
		namespaceDeleted = true
	}

	// Then the subsystem (only once its namespace is gone)
	if !namespaceDeleted && meta.NVMeOFNamespaceID > 0 {
		klog.Warningf("Skipping subsystem deletion because namespace %d deletion failed - subsystem %d cannot be deleted while namespace exists",
			meta.NVMeOFNamespaceID, meta.NVMeOFSubsystemID)
		deletionErrors = append(deletionErrors, errSubsystemDeletionSkipped)
	} else if err := s.deleteNVMeOFSubsystem(ctx, meta); err != nil {
		klog.Errorf("Failed to delete subsystem %d (ZVOL kept, will retry): %v", meta.NVMeOFSubsystemID, err)
		deletionErrors = append(deletionErrors, fmt.Errorf("subsystem deletion failed: %w", err))
	} else {
		klog.V(4).Infof("Successfully deleted subsystem %d", meta.NVMeOFSubsystemID)
	}

	if len(deletionErrors) > 0 {
		timer.ObserveError()
		return nil, status.Errorf(codes.Unavailable,
			"failed to remove NVMe-oF namespace/subsystem for volume %s (ZVOL kept so the deletion can be retried): %v",
			meta.Name, deletionErrors)
	}

	// Step 2: Delete the ZVOL last. If it still has dependent clones the deletion fails with
	// FailedPrecondition; the ZVOL keeps its properties, so a later retry finds it again.
	if meta.DatasetID != "" {
		if err := s.deleteZVOL(ctx, meta); err != nil {
			if tnsapi.IsDependentClones(err) {
				klog.Warningf("ZVOL %s has dependent clones — cannot delete it until the clones are removed", meta.DatasetID)
				timer.ObserveError()
				return nil, status.Errorf(codes.FailedPrecondition,
					"cannot delete volume %s: ZVOL %s has dependent clones; delete the cloned volumes first",
					meta.Name, meta.DatasetID)
			}
			klog.Errorf("ZVOL %s deletion failed: %v", meta.DatasetID, err)
			timer.ObserveError()
			return nil, status.Errorf(codes.Internal,
				"Failed to delete ZVOL %s: %v", meta.DatasetID, err)
		}
		klog.V(4).Infof("Successfully deleted ZVOL %s", meta.DatasetID)
	}

	klog.Infof("Deleted NVMe-oF volume: %s (namespace, subsystem and ZVOL)", meta.Name)
	metrics.DeleteVolumeCapacity(meta.Name, metrics.ProtocolNVMeOF)
	timer.ObserveSuccess()
	return &csi.DeleteVolumeResponse{}, nil
}

// deleteNVMeOFSubsystem deletes an NVMe-oF subsystem with retry logic for busy resources.
// This function first verifies all namespaces are removed, then unbinds from ports, then deletes the subsystem.
// TrueNAS will refuse to delete subsystems with active namespaces or port bindings.
func (s *ControllerService) deleteNVMeOFSubsystem(ctx context.Context, meta *VolumeMetadata) error {
	if meta.NVMeOFSubsystemID <= 0 {
		return nil
	}
	owned, err := s.ownedNVMeOFSubsystem(ctx, meta)
	if err != nil {
		return presentationLookupFailed(meta, err)
	}
	if !owned {
		// Gone, or the ID now belongs to another volume: nothing of ours to delete.
		s.forgetPresentationIDs(ctx, meta.DatasetID, tnsapi.PropertyNVMeSubsystemID)
		return nil
	}

	klog.V(4).Infof("Deleting NVMe-oF subsystem: ID=%d (with retry for busy resources)", meta.NVMeOFSubsystemID)

	// Step 1: Verify no namespaces are attached to this subsystem
	// TrueNAS will refuse to delete subsystems with active namespaces
	namespaces, err := s.apiClient.QueryNVMeOFNamespaces(ctx, subsystemNamespacesFilter(meta.NVMeOFSubsystemID))
	if err != nil {
		klog.Warningf("Failed to query namespaces for subsystem cleanup verification (continuing anyway): %v", err)
	} else {
		// Count namespaces still attached to this subsystem
		attachedCount := 0
		for _, ns := range namespaces {
			if ns.GetSubsystemID() == meta.NVMeOFSubsystemID {
				attachedCount++
				klog.Warningf("Namespace %d (NSID: %d, device: %s) still attached to subsystem %d",
					ns.ID, ns.NSID, ns.GetDevice(), meta.NVMeOFSubsystemID)
			}
		}
		if attachedCount > 0 {
			e := status.Errorf(codes.FailedPrecondition,
				"Cannot delete subsystem %d: %d namespace(s) still attached. TrueNAS requires all namespaces to be deleted first.",
				meta.NVMeOFSubsystemID, attachedCount)
			klog.Error(e)
			// Don't call timer.ObserveError() here - let the caller handle it
			return e
		}
		klog.V(4).Infof("Verified no namespaces attached to subsystem %d", meta.NVMeOFSubsystemID)
	}

	// Step 2: Query and unbind all port associations
	// TrueNAS may silently fail to delete subsystems with active port bindings
	bindings, err := s.apiClient.QuerySubsystemPortBindings(ctx, meta.NVMeOFSubsystemID)
	if err != nil {
		klog.Warningf("Failed to query port bindings for subsystem %d (continuing anyway): %v",
			meta.NVMeOFSubsystemID, err)
	} else if len(bindings) > 0 {
		klog.V(4).Infof("Unbinding subsystem %d from %d port(s)", meta.NVMeOFSubsystemID, len(bindings))
		for _, binding := range bindings {
			if unbindErr := s.apiClient.RemoveSubsystemFromPort(ctx, binding.ID); unbindErr != nil {
				// Log warning but continue - we still want to try deleting the subsystem
				klog.Warningf("Failed to unbind subsystem %d from port binding %d (continuing anyway): %v",
					meta.NVMeOFSubsystemID, binding.ID, unbindErr)
			} else {
				klog.V(4).Infof("Unbound subsystem %d from port binding %d", meta.NVMeOFSubsystemID, binding.ID)
			}
		}
	}

	// Step 3: Delete the subsystem with retry logic for busy resources
	retryConfig := retry.DeletionConfig("delete-nvmeof-subsystem")
	err = retry.WithRetryNoResult(ctx, retryConfig, func() error {
		deleteErr := s.apiClient.DeleteNVMeOFSubsystem(ctx, meta.NVMeOFSubsystemID)
		if deleteErr != nil && tnsapi.IsNotFound(deleteErr) {
			// Subsystem already deleted - not an error (idempotency)
			klog.V(4).Infof("Subsystem %d not found, assuming already deleted (idempotency)", meta.NVMeOFSubsystemID)
			return nil
		}
		return deleteErr
	})

	if err != nil {
		// All retries exhausted or non-retryable error
		e := status.Errorf(codes.Internal, "Failed to delete NVMe-oF subsystem %d: %v",
			meta.NVMeOFSubsystemID, err)
		klog.Error(e)
		return e
	}

	klog.V(4).Infof("Deleted NVMe-oF subsystem %d", meta.NVMeOFSubsystemID)
	s.forgetPresentationIDs(ctx, meta.DatasetID, tnsapi.PropertyNVMeSubsystemID)
	return nil
}

// deleteNVMeOFNamespace deletes an NVMe-oF namespace with retry logic for busy resources.
func (s *ControllerService) deleteNVMeOFNamespace(ctx context.Context, meta *VolumeMetadata) error {
	if meta.NVMeOFNamespaceID <= 0 {
		return nil
	}
	owned, err := s.ownedNVMeOFNamespace(ctx, meta)
	if err != nil {
		return presentationLookupFailed(meta, err)
	}
	if !owned {
		// Gone, or the ID now belongs to another volume: nothing of ours to delete.
		s.forgetPresentationIDs(ctx, meta.DatasetID, tnsapi.PropertyNVMeNamespaceID)
		meta.NVMeOFNamespaceID = 0
		return nil
	}

	klog.V(4).Infof("Deleting NVMe-oF namespace: ID=%d, ZVOL=%s, dataset=%s (with retry for busy resources)",
		meta.NVMeOFNamespaceID, meta.DatasetID, meta.DatasetName)

	retryConfig := retry.DeletionConfig("delete-nvmeof-namespace")
	err = retry.WithRetryNoResult(ctx, retryConfig, func() error {
		deleteErr := s.apiClient.DeleteNVMeOFNamespace(ctx, meta.NVMeOFNamespaceID)
		if deleteErr != nil && tnsapi.IsNotFound(deleteErr) {
			// Namespace already deleted - not an error (idempotency)
			klog.V(4).Infof("Namespace %d not found, assuming already deleted (idempotency)", meta.NVMeOFNamespaceID)
			return nil
		}
		return deleteErr
	})

	if err != nil {
		// All retries exhausted or non-retryable error
		e := status.Errorf(codes.Internal, "Failed to delete NVMe-oF namespace %d (ZVOL: %s): %v",
			meta.NVMeOFNamespaceID, meta.DatasetID, err)
		klog.Error(e)
		return e
	}

	klog.V(4).Infof("Deleted NVMe-oF namespace %d (ZVOL: %s)", meta.NVMeOFNamespaceID, meta.DatasetID)

	// Verify namespace is gone
	if err := s.verifyNamespaceDeletion(ctx, meta); err != nil {
		return err
	}
	s.forgetPresentationIDs(ctx, meta.DatasetID, tnsapi.PropertyNVMeNamespaceID)
	return nil
}

// verifyNamespaceDeletion verifies that a namespace has been fully deleted.
func (s *ControllerService) verifyNamespaceDeletion(ctx context.Context, meta *VolumeMetadata) error {
	klog.V(4).Infof("Verifying namespace %d deletion...", meta.NVMeOFNamespaceID)

	ns, queryErr := s.apiClient.QueryNVMeOFNamespaceByID(ctx, meta.NVMeOFNamespaceID)
	if queryErr != nil {
		// Query error - log but don't fail the deletion
		klog.V(4).Infof("Could not verify namespace deletion: %v", queryErr)
		return nil
	}

	if ns != nil {
		// Namespace still exists - return error to retry
		e := status.Errorf(codes.Internal, "Namespace %d still exists after deletion (NSID: %d, device: %s)",
			ns.ID, ns.NSID, ns.GetDevice())
		klog.Error(e)
		return e
	}

	klog.V(4).Infof("Verified namespace %d is fully deleted", meta.NVMeOFNamespaceID)
	return nil
}

// deleteZVOL deletes a ZVOL dataset with retry logic for busy resources.
// Uses a try-first approach: attempts direct deletion (which handles the common case where
// recursive=true succeeds), then falls back to snapshot cleanup + retry if the direct
// attempt fails. This avoids the expensive snapshot query in the common case.
func (s *ControllerService) deleteZVOL(ctx context.Context, meta *VolumeMetadata) error {
	if meta.DatasetID == "" {
		klog.Infof("deleteZVOL: DatasetID is empty, skipping deletion")
		return nil
	}

	klog.Infof("deleteZVOL: Starting deletion of ZVOL %s for volume %s", meta.DatasetID, meta.Name)

	// Try direct deletion first (common case: no dependent snapshots)
	firstErr := s.apiClient.DeleteDataset(ctx, meta.DatasetID)
	if firstErr == nil || tnsapi.IsNotFound(firstErr) {
		klog.Infof("deleteZVOL: Successfully deleted ZVOL %s", meta.DatasetID)
		return nil
	}

	// If dependent clones from deferred-destroy snapshots, promote them and retry
	if tnsapi.IsDependentClones(firstErr) {
		if err := s.tryPromoteAndDeleteDataset(ctx, meta.DatasetID); err == nil {
			return nil
		}
	}

	// Clean up non-CSI snapshots and retry
	klog.Infof("deleteZVOL: Direct deletion failed for %s: %v — cleaning up snapshots before retry",
		meta.DatasetID, firstErr)
	s.deleteDatasetSnapshots(ctx, meta.DatasetID)

	retryConfig := retry.DeletionConfig("delete-zvol")
	err := retry.WithRetryNoResult(ctx, retryConfig, func() error {
		deleteErr := s.apiClient.DeleteDataset(ctx, meta.DatasetID)
		if deleteErr != nil && tnsapi.IsNotFound(deleteErr) {
			return nil
		}
		return deleteErr
	})

	if err != nil {
		klog.Errorf("deleteZVOL: Failed to delete ZVOL %s: %v", meta.DatasetID, err)
		return status.Errorf(codes.Internal, "Failed to delete ZVOL %s: %v", meta.DatasetID, err)
	}

	klog.Infof("deleteZVOL: Successfully deleted ZVOL %s after snapshot cleanup", meta.DatasetID)
	return nil
}

// setupNVMeOFVolumeFromClone sets up NVMe-oF infrastructure for a cloned ZVOL.
// With independent subsystem architecture, creates a new subsystem for the clone.
func (s *ControllerService) setupNVMeOFVolumeFromClone(ctx context.Context, req *csi.CreateVolumeRequest, zvol *tnsapi.Dataset, server, _ string, info *cloneInfo) (*csi.CreateVolumeResponse, error) {
	klog.Infof("Setting up NVMe-oF namespace for cloned ZVOL: %s (from snapshot, type: %s, cloneMode: %s)", zvol.Name, zvol.Type, info.Mode)

	volumeName := req.GetName()
	timer := metrics.NewVolumeOperationTimer(metrics.ProtocolNVMeOF, "clone")
	params := req.GetParameters()

	// Validate that the dataset is a ZVOL (type=VOLUME), not a filesystem
	// This can happen if detached snapshot was created incorrectly
	if zvol.Type != datasetTypeVolume {
		klog.Errorf("Expected ZVOL (type=VOLUME) but got type=%q for dataset %s. "+
			"This can happen if the source detached snapshot was not a ZVOL.", zvol.Type, zvol.Name)
		// Cleanup the non-ZVOL dataset
		s.discardClone(ctx, zvol.ID, info)
		timer.ObserveError()
		return nil, status.Errorf(codes.Internal,
			"Cannot create NVMe-oF volume from snapshot: cloned dataset %s has type %q, expected VOLUME (ZVOL). "+
				"The source detached snapshot may not have been created correctly from an NVMe-oF volume.",
			zvol.Name, zvol.Type)
	}

	// Generate NQN for the cloned volume's dedicated subsystem
	nqnPrefix := params["subsystemNQN"]
	if nqnPrefix == "" {
		nqnPrefix = defaultNQNPrefix
	}
	subsystemNQN := generateNQN(nqnPrefix, volumeName)
	klog.Infof("Generated NQN for cloned volume: %s", subsystemNQN)

	// Parse optional port ID from StorageClass parameters
	var portID int
	if portIDStr := params["portID"]; portIDStr != "" {
		var err error
		portID, err = strconv.Atoi(portIDStr)
		if err != nil {
			timer.ObserveError()
			return nil, status.Errorf(codes.InvalidArgument, "invalid portID parameter: %v", err)
		}
	}

	// A ZVOL the caller cloned in this call is removed on failure; one an earlier attempt
	// cloned is kept. A subsystem, port binding or namespace left by an earlier attempt is
	// reused and kept.
	created := nvmeofCreated{zvol: !info.Reused}

	// Step 1: Get or create the dedicated subsystem for the cloned volume
	subsystem, subsystemIsNew, err := s.getOrCreateNVMeOFSubsystem(ctx, subsystemNQN, zvol.Name, timer)
	if err != nil {
		klog.Errorf("Failed to create NVMe-oF subsystem '%s', cleaning up: %v", subsystemNQN, err)
		s.cleanupNVMeOFCreate(ctx, created, zvol.ID, 0, 0)
		return nil, err
	}
	if subsystemIsNew {
		created.subsystemID = subsystem.ID
	}

	// Step 2: Bind subsystem to port
	boundPortID, portIsNew, err := s.ensureNVMeOFPortBinding(ctx, subsystem.ID, subsystemIsNew, portID, timer)
	if err != nil {
		klog.Errorf("Failed to bind subsystem to port, cleaning up: %v", err)
		s.cleanupNVMeOFCreate(ctx, created, zvol.ID, subsystem.ID, 0)
		return nil, err
	}
	created.portBound = portIsNew

	// Step 3: Create NVMe-oF namespace (NSID = 1)
	namespace, namespaceIsNew, err := s.getOrCreateNVMeOFNamespace(ctx, zvol, subsystem, subsystemIsNew, timer)
	if err != nil {
		klog.Errorf("Failed to create NVMe-oF namespace, cleaning up: %v", err)
		s.cleanupNVMeOFCreate(ctx, created, zvol.ID, subsystem.ID, boundPortID)
		return nil, err
	}
	if namespaceIsNew {
		waitForNVMeOFNamespaceInit()
	}

	// Get requested capacity
	requestedCapacity := req.GetCapacityRange().GetRequiredBytes()
	if requestedCapacity == 0 {
		requestedCapacity = 1 * 1024 * 1024 * 1024 // Default 1GB
	}

	// Get deleteStrategy from StorageClass parameters (default: "delete")
	deleteStrategy := params["deleteStrategy"]
	if deleteStrategy == "" {
		deleteStrategy = tnsapi.DeleteStrategyDelete
	}

	// Step 4: Store ZFS user properties for metadata tracking and ownership verification (Schema v1)
	props := tnsapi.NVMeOFVolumePropertiesV1(tnsapi.NVMeOFVolumeParams{
		VolumeID:       volumeName,
		CapacityBytes:  requestedCapacity,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		DeleteStrategy: deleteStrategy,
		SubsystemID:    subsystem.ID,
		NamespaceID:    namespace.ID,
		SubsystemNQN:   subsystem.NQN,
		PVCName:        params["csi.storage.k8s.io/pvc/name"],
		PVCNamespace:   params["csi.storage.k8s.io/pvc/namespace"],
		StorageClass:   params["csi.storage.k8s.io/sc/name"],
		ClusterID:      s.clusterID,
	})
	// Add clone source properties (including clone mode for dependency tracking)
	for k, v := range tnsapi.ClonedVolumePropertiesV2(tnsapi.ContentSourceSnapshot, info.SnapshotID, info.Mode, info.OriginSnapshot) {
		props[k] = v
	}
	if err := s.apiClient.SetDatasetProperties(ctx, zvol.ID, props); err != nil {
		// Non-fatal: volume works without properties, but deletion safety is reduced
		klog.Warningf("Failed to set ZFS properties on cloned ZVOL %s: %v (volume will still work)", zvol.ID, err)
	} else {
		klog.V(4).Infof("Set ZFS properties on cloned ZVOL %s: %v", zvol.ID, props)
	}

	// Set dataset comment from commentTemplate (if configured) — CloneSnapshot doesn't support setting comments
	if comment, commentErr := ResolveComment(req.GetParameters(), req.GetName()); commentErr == nil && comment != "" {
		if _, err := s.apiClient.UpdateDataset(ctx, zvol.ID, tnsapi.DatasetUpdateParams{Comments: comment}); err != nil {
			klog.Warningf("Failed to set comment on cloned ZVOL %s: %v (non-fatal)", zvol.ID, err)
		}
	}

	// Build volume metadata
	// IMPORTANT: Use subsystem.NQN (the full NQN from TrueNAS including UUID prefix),
	// not subsystemNQN (the short name we generated). TrueNAS adds a UUID prefix to create
	// the subnqn, and the node plugin must use this full NQN to connect.
	meta := VolumeMetadata{
		Name:              volumeName,
		Protocol:          ProtocolNVMeOF,
		DatasetID:         zvol.ID,
		DatasetName:       zvol.Name,
		Server:            server,
		NVMeOFSubsystemID: subsystem.ID,
		NVMeOFNamespaceID: namespace.ID,
		NVMeOFNQN:         subsystem.NQN, // Use full NQN from TrueNAS (subnqn), not short name
	}

	// Volume ID is the full dataset path for O(1) lookups
	volumeID := zvol.ID

	// Construct volume context with metadata for node plugin
	volumeContext := buildVolumeContext(meta)
	volumeContext[VolumeContextKeyNSID] = "1" // Always NSID 1 with independent subsystems
	volumeContext[VolumeContextKeyExpectedCapacity] = strconv.FormatInt(requestedCapacity, 10)
	// CRITICAL: Mark this volume as cloned from snapshot in VolumeContext
	// This signals to the node that the volume has existing data and should NEVER be formatted
	volumeContext[VolumeContextKeyClonedFromSnap] = VolumeContextValueTrue
	injectQueueParams(volumeContext, params["nvmeof.nr-io-queues"], params["nvmeof.queue-size"])

	klog.Infof("Created NVMe-oF volume from snapshot: %s (subsystem: %s, NSID: 1)", volumeName, subsystem.NQN)

	// Record volume capacity metric
	metrics.SetVolumeCapacity(volumeID, metrics.ProtocolNVMeOF, requestedCapacity)

	timer.ObserveSuccess()
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      volumeID,
			CapacityBytes: requestedCapacity,
			VolumeContext: volumeContext,
			ContentSource: &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Snapshot{
					Snapshot: &csi.VolumeContentSource_SnapshotSource{
						SnapshotId: info.SnapshotID,
					},
				},
			},
		},
	}, nil
}

// adoptNVMeOFVolume adopts an orphaned NVMe-oF volume by re-creating its subsystem and namespace.
// This is called when a volume is found by CSI name but needs to be adopted into a new cluster.
func (s *ControllerService) adoptNVMeOFVolume(ctx context.Context, req *csi.CreateVolumeRequest, dataset *tnsapi.DatasetWithProperties, params map[string]string) (*csi.CreateVolumeResponse, error) {
	timer := metrics.NewVolumeOperationTimer(metrics.ProtocolNVMeOF, "adopt")
	volumeName := req.GetName()
	klog.Infof("Adopting NVMe-oF volume: %s (dataset=%s)", volumeName, dataset.ID)

	// Get server parameter
	server := params["server"]
	if server == "" {
		timer.ObserveError()
		return nil, status.Error(codes.InvalidArgument, "server parameter is required for NVMe-oF volumes")
	}

	// Get requested capacity
	requestedCapacity := req.GetCapacityRange().GetRequiredBytes()
	if requestedCapacity == 0 {
		requestedCapacity = 1 * 1024 * 1024 * 1024 // 1 GiB default
	}

	// Parse optional port ID from StorageClass parameters
	var portID int
	if portIDStr := params["portID"]; portIDStr != "" {
		var err error
		portID, err = strconv.Atoi(portIDStr)
		if err != nil {
			timer.ObserveError()
			return nil, status.Errorf(codes.InvalidArgument, "invalid portID parameter: %v", err)
		}
	}

	// Check if subsystem already exists (by looking up stored NQN in properties)
	var subsystem *tnsapi.NVMeOFSubsystem
	var namespace *tnsapi.NVMeOFNamespace
	devicePath := "zvol/" + dataset.Name

	// Try to find existing subsystem by stored NQN
	if nqnProp, ok := dataset.UserProperties[tnsapi.PropertyNVMeSubsystemNQN]; ok && nqnProp.Value != "" {
		existingSubsys, err := s.apiClient.NVMeOFSubsystemByNQN(ctx, nqnProp.Value)
		if err == nil && existingSubsys != nil {
			subsystem = existingSubsys
			klog.Infof("Found existing subsystem for adopted volume: ID=%d, NQN=%s", subsystem.ID, subsystem.NQN)

			// Check if namespace exists in this subsystem
			ns, err := s.findExistingNVMeOFNamespace(ctx, devicePath, subsystem.ID)
			if err == nil && ns != nil {
				namespace = ns
				klog.Infof("Found existing namespace for adopted volume: ID=%d, NSID=%d", namespace.ID, namespace.NSID)
			}
		}
	}

	// If no subsystem found, create new one
	if subsystem == nil {
		nqnPrefix := params["subsystemNQN"]
		if nqnPrefix == "" {
			nqnPrefix = defaultNQNPrefix
		}
		subsystemNQN := generateNQN(nqnPrefix, volumeName)
		klog.Infof("Creating new subsystem for adopted volume: %s", subsystemNQN)

		newSubsys, err := s.apiClient.CreateNVMeOFSubsystem(ctx, tnsapi.NVMeOFSubsystemCreateParams{
			Name:         subsystemNQN,
			Subnqn:       subsystemNQN,
			AllowAnyHost: true,
		})
		if err != nil {
			timer.ObserveError()
			return nil, status.Errorf(codes.Internal, "Failed to create subsystem for adopted volume: %v", err)
		}
		subsystem = newSubsys
		klog.Infof("Created subsystem for adopted volume: ID=%d, NQN=%s", subsystem.ID, subsystem.NQN)

		// Bind to port
		if bindErr := s.bindSubsystemToPort(ctx, subsystem.ID, portID, timer); bindErr != nil {
			// Cleanup subsystem on failure
			cleanupCtx, cancel := cleanupContext(ctx)
			if delErr := s.apiClient.DeleteNVMeOFSubsystem(cleanupCtx, subsystem.ID); delErr != nil {
				klog.Errorf("Failed to cleanup subsystem after port bind failure: %v", delErr)
			}
			cancel()
			return nil, bindErr
		}
	}

	// If no namespace found, create one
	if namespace == nil {
		klog.Infof("Creating namespace for adopted volume: device=%s, subsystem=%d", devicePath, subsystem.ID)

		newNS, err := s.apiClient.CreateNVMeOFNamespace(ctx, tnsapi.NVMeOFNamespaceCreateParams{
			SubsysID:   subsystem.ID,
			DevicePath: devicePath,
			DeviceType: datasetTypeZVOL,
			NSID:       1, // Always NSID 1 with independent subsystems
		})
		if err != nil {
			timer.ObserveError()
			return nil, status.Errorf(codes.Internal, "Failed to create namespace for adopted volume: %v", err)
		}
		namespace = newNS
		klog.Infof("Created namespace for adopted volume: ID=%d, NSID=%d", namespace.ID, namespace.NSID)
	}

	// Update ZFS properties with new IDs
	deleteStrategy := params["deleteStrategy"]
	if deleteStrategy == "" {
		deleteStrategy = tnsapi.DeleteStrategyDelete
	}
	markAdoptable := params["markAdoptable"] == VolumeContextValueTrue

	props := tnsapi.NVMeOFVolumePropertiesV1(tnsapi.NVMeOFVolumeParams{
		VolumeID:       volumeName,
		CapacityBytes:  requestedCapacity,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
		DeleteStrategy: deleteStrategy,
		SubsystemID:    subsystem.ID,
		NamespaceID:    namespace.ID,
		SubsystemNQN:   subsystem.NQN,
		PVCName:        params["csi.storage.k8s.io/pvc/name"],
		PVCNamespace:   params["csi.storage.k8s.io/pvc/namespace"],
		StorageClass:   params["csi.storage.k8s.io/sc/name"],
		Adoptable:      markAdoptable,
		ClusterID:      s.clusterID,
	})
	if propErr := s.apiClient.SetDatasetProperties(ctx, dataset.ID, props); propErr != nil {
		klog.Warningf("Failed to update ZFS properties on adopted volume %s: %v", dataset.ID, propErr)
	}

	// Build response
	meta := VolumeMetadata{
		Name:              volumeName,
		Protocol:          ProtocolNVMeOF,
		DatasetID:         dataset.ID,
		DatasetName:       dataset.Name,
		Server:            server,
		NVMeOFSubsystemID: subsystem.ID,
		NVMeOFNamespaceID: namespace.ID,
		NVMeOFNQN:         subsystem.NQN,
	}

	volumeContext := buildVolumeContext(meta)
	volumeContext[VolumeContextKeyNSID] = "1"
	volumeContext[VolumeContextKeyExpectedCapacity] = strconv.FormatInt(requestedCapacity, 10)
	injectQueueParams(volumeContext, params["nvmeof.nr-io-queues"], params["nvmeof.queue-size"])

	// Record volume capacity metric
	metrics.SetVolumeCapacity(dataset.ID, metrics.ProtocolNVMeOF, requestedCapacity)

	klog.Infof("Successfully adopted NVMe-oF volume: %s (subsystem=%s, namespaceID=%d)", volumeName, subsystem.NQN, namespace.ID)
	timer.ObserveSuccess()

	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			VolumeId:      dataset.ID,
			CapacityBytes: requestedCapacity,
			VolumeContext: volumeContext,
		},
	}, nil
}

// expandNVMeOFVolume expands an NVMe-oF volume by updating the ZVOL size.
//
//nolint:dupl // Similar to expandNFSVolume but with different parameters (Volsize vs Quota, NodeExpansionRequired)
func (s *ControllerService) expandNVMeOFVolume(ctx context.Context, meta *VolumeMetadata, requiredBytes int64) (*csi.ControllerExpandVolumeResponse, error) {
	timer := metrics.NewVolumeOperationTimer(metrics.ProtocolNVMeOF, "expand")
	klog.V(4).Infof("Expanding NVMe-oF volume: %s (ZVOL: %s) to %d bytes", meta.Name, meta.DatasetName, requiredBytes)

	if meta.DatasetID == "" {
		timer.ObserveError()
		return nil, status.Error(codes.InvalidArgument, "dataset ID not found in volume metadata")
	}

	// For NVMe-oF volumes (ZVOLs), we update the volsize property
	klog.V(4).Infof("Expanding NVMe-oF ZVOL - DatasetID: %s, DatasetName: %s, New Size: %d bytes",
		meta.DatasetID, meta.DatasetName, requiredBytes)

	updateParams := tnsapi.DatasetUpdateParams{
		Volsize: &requiredBytes,
	}

	_, err := s.apiClient.UpdateDataset(ctx, meta.DatasetID, updateParams)
	if err != nil {
		// Provide detailed error information to help diagnose dataset issues
		klog.Errorf("Failed to update ZVOL %s (Name: %s): %v", meta.DatasetID, meta.DatasetName, err)
		timer.ObserveError()
		return nil, status.Errorf(codes.Internal,
			"Failed to update ZVOL size for dataset '%s' (Name: '%s'). "+
				"The dataset may not exist on TrueNAS - verify it exists at Storage > Pools. "+
				"Error: %v", meta.DatasetID, meta.DatasetName, err)
	}

	klog.Infof("Expanded NVMe-oF volume: %s to %d bytes", meta.Name, requiredBytes)

	// Update volume capacity metric
	s.recordCapacity(ctx, meta.DatasetID, requiredBytes)
	metrics.SetVolumeCapacity(meta.Name, metrics.ProtocolNVMeOF, requiredBytes)

	timer.ObserveSuccess()
	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         requiredBytes,
		NodeExpansionRequired: true, // NVMe-oF volumes require node-side filesystem expansion
	}, nil
}

// subsystemNamespacesFilter selects the namespaces of one subsystem (nvmet.namespace.query).
// Callers still check GetSubsystemID() client-side.
func subsystemNamespacesFilter(subsystemID int) []interface{} {
	return []interface{}{[]interface{}{"subsys_id", "=", subsystemID}}
}
