package restic

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/util/joblifecycle"
	resticutil "github.com/harvester/harvester/pkg/util/restic"
)

var snapshotIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type uploadResult struct {
	Version    int    `json:"version"`
	Attempt    string `json:"attempt"`
	SnapshotID string `json:"snapshotID"`
}

// The Pod supplies only the upload result. Bind it to the validated Kubernetes
// identities here, before any tag Job can run.
type uploadReceipt struct {
	uploadResult
	JobUID       types.UID `json:"jobUID"`
	RepositoryID string    `json:"repositoryID"`
	Volume       string    `json:"volume"`
}

func (re *ResticEngine) checkpoint(
	vmb *harvesterv1.VirtualMachineBackup, vb *harvesterv1.VolumeBackup, job *batchv1.Job,
) (uploadReceipt, error) {
	receipt, err := re.newReceipt(vmb, vb, job)
	if err != nil {
		return uploadReceipt{}, err
	}
	if value, ok := job.Annotations[resticutil.ReceiptAnnotation]; ok {
		return decodeReceipt(job.Name, value, receipt)
	}

	result, err := re.readUploadResult(job)
	if err != nil {
		return uploadReceipt{}, err
	}
	receipt.SnapshotID = result.SnapshotID
	if result != receipt.uploadResult || !snapshotIDPattern.MatchString(result.SnapshotID) {
		return uploadReceipt{}, fmt.Errorf("invalid termination receipt for upload %s", job.Name)
	}
	return receipt, re.saveReceipt(vmb, job.Name, receipt)
}

func (re *ResticEngine) newReceipt(
	vmb *harvesterv1.VirtualMachineBackup, vb *harvesterv1.VolumeBackup, job *batchv1.Job,
) (uploadReceipt, error) {
	receipt := uploadReceipt{
		uploadResult: uploadResult{Version: 1, Attempt: job.Annotations[resticutil.AttemptAnnotation]},
		JobUID:       job.UID,
		RepositoryID: re.vmbo.GetRepositoryID(vmb),
		Volume:       re.volumeSnapshotName(vb),
	}
	if receipt.Attempt == "" || receipt.JobUID == "" || receipt.Volume == "" ||
		receipt.RepositoryID == "" || receipt.RepositoryID != job.Annotations[targetAnnotation] {
		return uploadReceipt{}, fmt.Errorf("invalid upload identity for %s", job.Name)
	}
	return receipt, nil
}

func decodeReceipt(jobName, value string, expected uploadReceipt) (uploadReceipt, error) {
	var saved uploadReceipt
	if err := json.Unmarshal([]byte(value), &saved); err != nil {
		return uploadReceipt{}, fmt.Errorf("decoding receipt for %s: %w", jobName, err)
	}
	expected.SnapshotID = saved.SnapshotID
	if saved != expected || !snapshotIDPattern.MatchString(saved.SnapshotID) {
		return uploadReceipt{}, fmt.Errorf("invalid receipt for upload %s", jobName)
	}
	return saved, nil
}

func (re *ResticEngine) saveReceipt(
	vmb *harvesterv1.VirtualMachineBackup, jobName string, receipt uploadReceipt,
) error {
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	value := string(data)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := joblifecycle.GetJob(re.jobClient, vmb, vmBackupKind, jobName)
		if err != nil {
			return err
		}
		if current.UID != receipt.JobUID || !resticutil.Succeeded(current) ||
			current.Annotations[resticutil.AttemptAnnotation] != receipt.Attempt ||
			current.Annotations[targetAnnotation] != receipt.RepositoryID {
			return fmt.Errorf("upload %s changed before checkpoint", jobName)
		}
		previous, exists := current.Annotations[resticutil.ReceiptAnnotation]
		if previous == value {
			return nil
		}
		if exists {
			return fmt.Errorf("conflicting receipt for upload %s", jobName)
		}

		updated := current.DeepCopy()
		updated.Annotations[resticutil.ReceiptAnnotation] = value
		_, err = re.jobClient.Update(updated)
		return err
	})
}

func (re *ResticEngine) readUploadResult(job *batchv1.Job) (uploadResult, error) {
	pods, err := re.scheduler.Client.CoreV1().Pods(job.Namespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: batchv1.ControllerUidLabel + "=" + string(job.UID),
	})
	if err != nil {
		return uploadResult{}, fmt.Errorf("listing Pods of upload %s: %w", job.Name, err)
	}
	var result *uploadResult
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !successfulUploadPod(pod, job) {
			continue
		}
		result, err = mergePodResult(job.Name, pod, result)
		if err != nil {
			return uploadResult{}, err
		}
	}
	if result == nil {
		return uploadResult{}, fmt.Errorf(
			"missing successful Pod receipt for upload %s, cannot safely tag or repeat upload", job.Name)
	}
	return *result, nil
}

func successfulUploadPod(pod *corev1.Pod, job *batchv1.Job) bool {
	owner := metav1.GetControllerOf(pod)
	return pod.Status.Phase == corev1.PodSucceeded && owner != nil &&
		owner.UID == job.UID && owner.Name == job.Name &&
		owner.Kind == "Job" && owner.APIVersion == batchv1.SchemeGroupVersion.String()
}

// Multiple successful Pods are safe only if they report the same upload.
func mergePodResult(jobName string, pod *corev1.Pod, result *uploadResult) (*uploadResult, error) {
	for _, status := range pod.Status.ContainerStatuses {
		exit := status.State.Terminated
		if status.Name != "backup" || exit == nil || exit.ExitCode != 0 {
			continue
		}
		var candidate uploadResult
		if err := json.Unmarshal([]byte(exit.Message), &candidate); err != nil {
			return nil, fmt.Errorf("malformed upload receipt from Pod %s", pod.Name)
		}
		if result != nil && *result != candidate {
			return nil, fmt.Errorf("conflicting Pod receipts for upload %s", jobName)
		}
		result = &candidate
	}
	return result, nil
}
