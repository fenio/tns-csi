package nfs_test

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"github.com/fenio/tns-csi/tests/e2e/framework"
)

var _ = Describe("NFS Delete Strategy Retain", func() {
	var f *framework.Framework
	var ctx context.Context
	var err error

	// Timeouts
	const (
		pvcTimeout    = 120 * time.Second
		podTimeout    = 120 * time.Second
		deleteTimeout = 60 * time.Second
	)

	BeforeEach(func() {
		ctx = context.Background()
		f, err = framework.NewFramework()
		Expect(err).NotTo(HaveOccurred())

		err = f.Setup("nfs")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		if f != nil {
			f.Teardown()
		}
	})

	// A retained volume that was expanded binds again when its PVC is re-created at the
	// expanded size. The driver used to compare the request with the share comment, which
	// keeps the size from creation, and left the PVC Pending with AlreadyExists (#363).
	It("re-binds an expanded retained volume when its PVC is re-created", func() {
		By("Creating a StorageClass with a fixed nameTemplate and deleteStrategy=retain")
		scName := "tns-csi-nfs-retain-named"
		err = f.K8s.CreateStorageClassWithParams(ctx, scName, "tns.csi.io", map[string]string{
			"protocol":       "nfs",
			"server":         f.Config.TrueNASHost,
			"pool":           f.Config.TrueNASPool,
			"deleteStrategy": "retain",
			"nameTemplate":   "{{ .PVCNamespace }}-{{ .PVCName }}",
		})
		Expect(err).NotTo(HaveOccurred())
		f.Cleanup.Add(func() error { return f.K8s.DeleteStorageClass(context.Background(), scName) })

		pvcOpts := framework.PVCOptions{
			Name: "retain-expand", StorageClassName: scName, Size: "1Gi",
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
		}
		By("Creating a 1Gi PVC and writing data")
		_, err = f.CreatePVC(ctx, pvcOpts)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.K8s.WaitForPVCBound(ctx, pvcOpts.Name, pvcTimeout)).To(Succeed())
		var pvName, datasetPath, newPV, out string
		pvName, err = f.K8s.GetPVName(ctx, pvcOpts.Name)
		Expect(err).NotTo(HaveOccurred())
		datasetPath, err = f.K8s.GetVolumeHandle(ctx, pvName)
		Expect(err).NotTo(HaveOccurred())
		// Registered before the second PVC, so it runs after that PVC's cleanup.
		f.Cleanup.Add(func() error {
			cctx := context.Background()
			if shareErr := f.TrueNAS.DeleteNFSShare(cctx, "/mnt/"+datasetPath); shareErr != nil {
				GinkgoWriter.Printf("deleting the retained share: %v\n", shareErr)
			}
			return f.TrueNAS.DeleteDataset(cctx, datasetPath)
		})
		var pod *corev1.Pod
		pod, err = f.CreatePod(ctx, framework.PodOptions{Name: "retain-expand-pod", PVCName: pvcOpts.Name, MountPath: "/data"})
		Expect(err).NotTo(HaveOccurred())
		Expect(f.K8s.WaitForPodReady(ctx, pod.Name, podTimeout)).To(Succeed())
		_, err = f.K8s.ExecInPod(ctx, pod.Name, []string{"sh", "-c", "echo kept > /data/marker && sync"})
		Expect(err).NotTo(HaveOccurred())

		By("Expanding the PVC to 2Gi")
		Expect(f.K8s.ExpandPVC(ctx, pvcOpts.Name, "2Gi")).To(Succeed())
		Expect(f.K8s.WaitForPVCCapacity(ctx, pvcOpts.Name, "2Gi", 5*time.Minute)).To(Succeed())

		By("Deleting the pod, the PVC and the PV; the dataset and share stay")
		Expect(f.K8s.DeletePod(ctx, pod.Name)).To(Succeed())
		Expect(f.K8s.WaitForPodDeleted(ctx, pod.Name, deleteTimeout)).To(Succeed())
		Expect(f.K8s.DeletePVC(ctx, pvcOpts.Name)).To(Succeed())
		Expect(f.K8s.WaitForPVCDeleted(ctx, pvcOpts.Name, deleteTimeout)).To(Succeed())
		Expect(f.K8s.WaitForPVDeleted(ctx, pvName, deleteTimeout)).To(Succeed())
		var exists bool
		exists, err = f.TrueNAS.DatasetExists(ctx, datasetPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeTrue(), "the retained dataset %s should still exist", datasetPath)

		By("Re-creating the PVC at its expanded size")
		pvcOpts.Size = "2Gi"
		_, err = f.CreatePVC(ctx, pvcOpts)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.K8s.WaitForPVCBound(ctx, pvcOpts.Name, pvcTimeout)).To(Succeed(),
			"the re-created PVC should bind to the expanded retained volume")
		newPV, err = f.K8s.GetPVName(ctx, pvcOpts.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(f.K8s.GetVolumeHandle(ctx, newPV)).To(Equal(datasetPath))

		By("Reading the data written before the expansion")
		pod, err = f.CreatePod(ctx, framework.PodOptions{Name: "retain-expand-pod2", PVCName: pvcOpts.Name, MountPath: "/data"})
		Expect(err).NotTo(HaveOccurred())
		Expect(f.K8s.WaitForPodReady(ctx, pod.Name, podTimeout)).To(Succeed())
		out, err = f.K8s.ExecInPod(ctx, pod.Name, []string{"cat", "/data/marker"})
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("kept"))
	})

	It("should retain TrueNAS resources when deleteStrategy=retain is set", func() {
		By("Creating StorageClass with deleteStrategy=retain")
		retainStorageClass := "tns-csi-nfs-retain"
		err = f.K8s.CreateStorageClassWithParams(ctx, retainStorageClass, "tns.csi.io", map[string]string{
			"protocol":       "nfs",
			"server":         f.Config.TrueNASHost,
			"pool":           f.Config.TrueNASPool,
			"deleteStrategy": "retain",
		})
		Expect(err).NotTo(HaveOccurred())
		f.Cleanup.Add(func() error {
			return f.K8s.DeleteStorageClass(ctx, retainStorageClass)
		})

		By("Creating a PVC with retain StorageClass")
		pvcName := "test-pvc-retain"
		pvc, err := f.CreatePVC(ctx, framework.PVCOptions{
			Name:             pvcName,
			StorageClassName: retainStorageClass,
			Size:             "1Gi",
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(pvc).NotTo(BeNil())

		By("Waiting for PVC to be bound")
		err = f.K8s.WaitForPVCBound(ctx, pvcName, pvcTimeout)
		Expect(err).NotTo(HaveOccurred())

		By("Getting PV name and volume handle for later verification")
		pvName, err := f.K8s.GetPVName(ctx, pvcName)
		Expect(err).NotTo(HaveOccurred())
		Expect(pvName).NotTo(BeEmpty())

		volumeHandle, err := f.K8s.GetVolumeHandle(ctx, pvName)
		Expect(err).NotTo(HaveOccurred())
		Expect(volumeHandle).NotTo(BeEmpty())

		// Volume handle is the full dataset path (e.g., pool/parent/pvc-xxx)
		datasetPath := volumeHandle
		// NFS share path format: /mnt/<datasetPath>
		nfsSharePath := "/mnt/" + volumeHandle
		GinkgoWriter.Printf("Volume handle: %s\n", volumeHandle)
		GinkgoWriter.Printf("Expected dataset path on TrueNAS: %s\n", datasetPath)
		GinkgoWriter.Printf("Expected NFS share path on TrueNAS: %s\n", nfsSharePath)

		By("Creating a POD to verify volume works")
		podName := "test-pod-retain"
		pod, err := f.CreatePod(ctx, framework.PodOptions{
			Name:      podName,
			PVCName:   pvcName,
			MountPath: "/data",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod).NotTo(BeNil())

		By("Waiting for POD to be ready")
		err = f.K8s.WaitForPodReady(ctx, podName, podTimeout)
		Expect(err).NotTo(HaveOccurred())

		By("Writing test data to verify volume is working")
		testData := "Retain Test Data"
		_, err = f.K8s.ExecInPod(ctx, podName, []string{
			"sh", "-c", fmt.Sprintf("echo '%s' > /data/retain-test.txt", testData),
		})
		Expect(err).NotTo(HaveOccurred())

		By("Deleting the POD")
		err = f.K8s.DeletePod(ctx, podName)
		Expect(err).NotTo(HaveOccurred())
		err = f.K8s.WaitForPodDeleted(ctx, podName, deleteTimeout)
		Expect(err).NotTo(HaveOccurred())

		By("Deleting the PVC (triggers DeleteVolume with retain strategy)")
		err = f.K8s.DeletePVC(ctx, pvcName)
		Expect(err).NotTo(HaveOccurred())
		err = f.K8s.WaitForPVCDeleted(ctx, pvcName, deleteTimeout)
		Expect(err).NotTo(HaveOccurred())

		By("Waiting for PV to be deleted from Kubernetes")
		err = f.K8s.WaitForPVDeleted(ctx, pvName, deleteTimeout)
		Expect(err).NotTo(HaveOccurred())

		By("Verifying dataset still exists on TrueNAS")
		Expect(f.TrueNAS).NotTo(BeNil(), "TrueNAS verifier must be available for this test")
		exists, err := f.TrueNAS.DatasetExists(ctx, datasetPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeTrue(), "Dataset should still exist on TrueNAS after PVC deletion with deleteStrategy=retain")

		By("Verifying NFS share still exists on TrueNAS")
		shareExists, err := f.TrueNAS.NFSShareExists(ctx, nfsSharePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(shareExists).To(BeTrue(), "NFS share should still exist on TrueNAS after PVC deletion with deleteStrategy=retain")

		By("Dataset and NFS share confirmed to still exist on TrueNAS - retain strategy working correctly")
		GinkgoWriter.Printf("Successfully verified dataset %s was retained on TrueNAS\n", datasetPath)
		GinkgoWriter.Printf("Successfully verified NFS share %s was retained on TrueNAS\n", nfsSharePath)

		By("Cleaning up retained NFS share from TrueNAS")
		err = f.TrueNAS.DeleteNFSShare(ctx, nfsSharePath)
		Expect(err).NotTo(HaveOccurred(), "Failed to delete retained NFS share from TrueNAS")

		By("Cleaning up retained dataset from TrueNAS")
		err = f.TrueNAS.DeleteDataset(ctx, datasetPath)
		Expect(err).NotTo(HaveOccurred(), "Failed to delete retained dataset from TrueNAS")

		By("Verifying dataset was successfully deleted from TrueNAS")
		exists, err = f.TrueNAS.DatasetExists(ctx, datasetPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeFalse(), "Dataset should no longer exist on TrueNAS after cleanup")

		By("Verifying NFS share was successfully deleted from TrueNAS")
		shareExists, err = f.TrueNAS.NFSShareExists(ctx, nfsSharePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(shareExists).To(BeFalse(), "NFS share should no longer exist on TrueNAS after cleanup")

		By("Cleanup verified - dataset and NFS share successfully removed from TrueNAS")
		GinkgoWriter.Printf("Successfully cleaned up dataset %s from TrueNAS\n", datasetPath)
		GinkgoWriter.Printf("Successfully cleaned up NFS share %s from TrueNAS\n", nfsSharePath)
	})
})
