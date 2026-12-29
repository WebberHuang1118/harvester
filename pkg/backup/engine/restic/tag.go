package restic

import (
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/backup/engine"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/datamover"
	"github.com/harvester/harvester/pkg/util/jobcredentials"
	"github.com/harvester/harvester/pkg/util/joblifecycle"
	resticutil "github.com/harvester/harvester/pkg/util/restic"
)

func (re *ResticEngine) syncUpload(
	vmb *harvesterv1.VirtualMachineBackup, vb *harvesterv1.VolumeBackup, upload *batchv1.Job,
) error {
	if !resticutil.Succeeded(upload) {
		if resticutil.Failed(upload) || upload.DeletionTimestamp != nil {
			return fmt.Errorf("restic upload %s failed or was interrupted", upload.Name)
		}
		re.refreshProgress(vb, upload.Namespace, upload.Name)
		return engine.ErrRetryLater
	}

	receipt, err := re.checkpoint(vmb, vb, upload)
	if err != nil {
		return err
	}
	// Read back the persisted receipt before starting the writer.
	if upload.Annotations[resticutil.ReceiptAnnotation] == "" {
		return engine.ErrRetryLater
	}

	tag, err := re.ensureTagJob(vmb, upload, receipt)
	if err != nil {
		return err
	}
	return re.syncTag(vmb, vb, upload, tag)
}

func (re *ResticEngine) ensureTagJob(
	vmb *harvesterv1.VirtualMachineBackup, upload *batchv1.Job, receipt uploadReceipt,
) (*batchv1.Job, error) {
	name := joblifecycle.Name(tagJobNamePrefix, vmb, receipt.Volume)
	tag, err := joblifecycle.GetJob(re.jobClient, vmb, vmBackupKind, name)
	if apierrors.IsNotFound(err) {
		if err := re.createTagJob(vmb, upload, receipt, name); err != nil {
			return nil, err
		}
		return nil, engine.ErrRetryLater
	}
	if err != nil {
		return nil, err
	}
	if tag.Labels[resticutil.PhaseLabel] != resticutil.Tag ||
		tag.Annotations[resticutil.AttemptAnnotation] != receipt.Attempt ||
		tag.Annotations[resticutil.ReceiptAnnotation] != upload.Annotations[resticutil.ReceiptAnnotation] {
		err := fmt.Errorf("tag Job %s does not match the completed upload", name)
		return nil, re.scheduler.MarkWriterUnavailable(tag, err)
	}
	return tag, nil
}

func (re *ResticEngine) syncTag(
	vmb *harvesterv1.VirtualMachineBackup, vb *harvesterv1.VolumeBackup, upload, tag *batchv1.Job,
) error {
	if resticutil.Succeeded(tag) {
		_, err := re.markReady(vb)
		return err
	}
	if tag.DeletionTimestamp != nil {
		if err := datamover.StopJob(re.scheduler.Client, vmb, vmBackupKind, tag.Name); err != nil {
			return err
		}
		return engine.ErrRetryLater
	}
	if resticutil.Failed(tag) {
		return fmt.Errorf("restic tag Job %s failed, retained upload %s for recovery", tag.Name, upload.Name)
	}

	client := jobcredentials.Client{Jobs: re.jobClient, Secrets: re.secretClient}
	if err := re.scheduler.Ensure(client, tag, func() (map[string][]byte, error) {
		return re.tagCredentials(vmb, upload)
	}); err != nil {
		return err
	}
	return engine.ErrRetryLater
}

func (re *ResticEngine) createTagJob(
	vmb *harvesterv1.VirtualMachineBackup, upload *batchv1.Job, receipt uploadReceipt, name string,
) error {
	runtime, err := re.jobRuntime(vmb, name)
	if err != nil {
		return err
	}
	data, err := re.tagCredentials(vmb, upload)
	if err != nil {
		return err
	}
	tags := re.snapshotTags(vmb, receipt.Volume)
	command := resticutil.TagCommand(runtime.Command, tags, receipt.Attempt, receipt.SnapshotID)
	tag := newMetadataJob(runtime, "tag", command, name)
	tag.Labels[resticutil.PhaseLabel] = resticutil.Tag
	tag.Annotations = map[string]string{
		resticutil.AttemptAnnotation: receipt.Attempt,
		resticutil.ReceiptAnnotation: upload.Annotations[resticutil.ReceiptAnnotation],
	}
	return re.createJob(vmb, tag, data)
}

func (re *ResticEngine) tagCredentials(vmb *harvesterv1.VirtualMachineBackup, upload *batchv1.Job) (map[string][]byte, error) {
	client := jobcredentials.Client{Jobs: re.jobClient, Secrets: re.secretClient}
	data, err := client.Credentials(upload)
	if apierrors.IsNotFound(err) {
		return re.targets.ThirdPartyCredentials(re.vmbo.GetBackupTarget(vmb), resticutil.PasswordKey)
	}
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		util.AWSAccessKey:      data[util.AWSAccessKey],
		util.AWSSecretKey:      data[util.AWSSecretKey],
		resticutil.PasswordKey: data[resticutil.PasswordKey],
	}, nil
}
