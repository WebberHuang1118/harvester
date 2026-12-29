package restic

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/harvester/harvester/pkg/backup/engine"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util"
	"github.com/harvester/harvester/pkg/util/jobcredentials"
	"github.com/harvester/harvester/pkg/util/joblifecycle"
	resticutil "github.com/harvester/harvester/pkg/util/restic"
)

func resultPod(t *testing.T, job *batchv1.Job) *corev1.Pod {
	t.Helper()
	result := uploadResult{
		Version: 1, Attempt: job.Annotations[resticutil.AttemptAnnotation], SnapshotID: strings.Repeat("a", 64),
	}
	message, err := json.Marshal(result)
	require.NoError(t, err)
	owner := metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "upload-pod", Namespace: job.Namespace,
			Labels:          map[string]string{batchv1.ControllerUidLabel: string(job.UID)},
			OwnerReferences: []metav1.OwnerReference{*owner}},
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "backup", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(message)}},
		}}},
	}
}

func TestUploadCheckpoint(t *testing.T) {
	ctx := context.Background()
	re, vmb, client := forgetFixture(t)
	vmb.DeletionTimestamp = nil
	vb := &vmb.Status.VolumeBackups[0]
	name, err := re.jobName(vmb, vb)
	require.NoError(t, err)
	require.NoError(t, re.createUploadJob(vmb, vb, "clone", name))
	require.NoError(t, re.createCheckJob(vmb, vb, "earlier-reader"))
	jobs := client.BatchV1().Jobs(joblifecycle.Namespace)
	pods := client.CoreV1().Pods(joblifecycle.Namespace)
	job := completeJob(t, client, joblifecycle.Namespace, name)
	require.Nil(t, job.Spec.TTLSecondsAfterFinished)
	require.NotContains(t, job.Spec.Template.Spec.Containers[0].Args[0], "harvester-complete")
	pod := resultPod(t, job)
	_, err = pods.Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	conflict := true
	client.PrependReactor("update", "jobs", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if conflict {
			conflict = false
			return true, nil, apierrors.NewConflict(batchv1.Resource("jobs"), name, errors.New("changed"))
		}
		return false, nil, nil
	})
	require.ErrorIs(t, re.reconcileUpload(vmb, vb), engine.ErrRetryLater)
	require.Nil(t, vb.ReadyToUse)
	job = forgetJob(t, client, job.Namespace, name)
	require.Contains(t, job.Annotations[resticutil.ReceiptAnnotation], string(job.UID))
	tagName := joblifecycle.Name(tagJobNamePrefix, vmb, *vb.Name)
	_, err = jobs.Get(ctx, tagName, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "tagging must wait until the saved receipt is read back")
	require.NoError(t, pods.Delete(ctx, pod.Name, metav1.DeleteOptions{}))
	targets := client.HarvesterhciV1beta1().Settings()
	target, err := targets.Get(ctx, settings.BackupTargetSettingName, metav1.GetOptions{})
	require.NoError(t, err)
	target.Value = strings.ReplaceAll(target.Value, "s3.test:9000", "new.test:9000")
	require.Contains(t, target.Value, "new.test:9000")
	_, err = targets.Update(ctx, target, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, client.CoreV1().Secrets(util.LonghornSystemNamespaceName).Delete(
		ctx, util.BackupTargetSecretName, metav1.DeleteOptions{}))
	restarted := *re
	require.ErrorIs(t, restarted.reconcileUpload(vmb, vb), engine.ErrRetryLater)
	tag := forgetJob(t, client, job.Namespace, tagName)
	require.True(t, *tag.Spec.Suspend)
	reader := completeJob(t, client, job.Namespace, "earlier-reader")
	require.ErrorIs(t, restarted.reconcileUpload(vmb, vb), engine.ErrRetryLater)
	tag = forgetJob(t, client, job.Namespace, tagName)
	require.False(t, *tag.Spec.Suspend)
	require.NoError(t, jobs.Delete(ctx, reader.Name, metav1.DeleteOptions{}))
	require.Contains(t, tag.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
		Name: "RESTIC_REPOSITORY", Value: "s3:http://s3.test:9000/test/restic",
	})
	require.Nil(t, tag.Spec.TTLSecondsAfterFinished)
	require.Empty(t, tag.Spec.Template.Spec.Containers[0].VolumeDevices)
	require.Contains(t, tag.Spec.Template.Spec.Containers[0].Args[0], strings.Repeat("a", 64))
	secret, err := re.secretClient.Get(tag.Namespace, jobcredentials.Name(tagName), metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, metav1.IsControlledBy(secret, tag))
	require.Equal(t, []byte("access"), secret.Data[util.AWSAccessKey])
	tag.Status.Failed = 1
	_, err = jobs.UpdateStatus(ctx, tag, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorIs(t, restarted.reconcileUpload(vmb, vb), engine.ErrRetryLater)
	tag.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	_, err = jobs.UpdateStatus(ctx, tag, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, restarted.reconcileUpload(vmb, vb), "retained upload")
	require.Nil(t, vb.ReadyToUse)
	// Replacing only the failed tag must use the original upload even after
	// the source credentials and successful Pod have disappeared.
	old := tag
	now := metav1.Now()
	old.DeletionTimestamp = &now
	_, err = jobs.Update(ctx, old, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorIs(t, restarted.reconcileUpload(vmb, vb), engine.ErrRetryLater)
	require.NoError(t, client.CoreV1().Secrets(old.Namespace).Delete(ctx, secret.Name, metav1.DeleteOptions{}))
	require.ErrorIs(t, restarted.reconcileUpload(vmb, vb), engine.ErrRetryLater)
	tag = forgetJob(t, client, job.Namespace, tagName)
	require.NotEqual(t, old.UID, tag.UID)
	require.Equal(t, old.Annotations[resticutil.ReceiptAnnotation], tag.Annotations[resticutil.ReceiptAnnotation])
	require.False(t, *tag.Spec.Suspend)
	completeJob(t, client, job.Namespace, tagName)
	for range 2 {
		// A failed status update leaves the next reconcile with the old copy.
		copy := vmb.DeepCopy()
		require.NoError(t, restarted.reconcileUpload(copy, &copy.Status.VolumeBackups[0]))
		require.True(t, *copy.Status.VolumeBackups[0].ReadyToUse)
		require.Equal(t, job.UID, forgetJob(t, client, job.Namespace, name).UID)
	}
	require.NoError(t, re.stopVolumeJobs(vmb, vb))
	list, err := jobs.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Empty(t, list.Items)
}

func TestOrphanedTagStopsUpload(t *testing.T) {
	re, vmb, client := forgetFixture(t)
	vmb.DeletionTimestamp = nil
	vb := &vmb.Status.VolumeBackups[0]
	uploadName, err := re.jobName(vmb, vb)
	require.NoError(t, err)
	tag := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      joblifecycle.Name(tagJobNamePrefix, vmb, *vb.Name),
		Namespace: joblifecycle.Namespace,
		Labels:    resticutil.JobLabels(map[string]string{resticutil.PhaseLabel: resticutil.Tag}),
	}}
	joblifecycle.Track(&tag.ObjectMeta, vmb, vmBackupKind)
	_, err = client.BatchV1().Jobs(tag.Namespace).Create(t.Context(), tag, metav1.CreateOptions{})
	require.NoError(t, err)

	client.ClearActions()
	err = re.reconcileUpload(vmb, vb)
	require.EqualError(t, err, "upload checkpoint "+uploadName+" is missing for tag Job "+tag.Name)
	for _, action := range client.Actions() {
		require.NotEqual(t, "create", action.GetVerb(), "a missing checkpoint must not start another backup")
	}
}

func TestMismatchedTag(t *testing.T) {
	re, vmb, client := forgetFixture(t)
	vmb.DeletionTimestamp = nil
	vb := &vmb.Status.VolumeBackups[0]
	name, err := re.jobName(vmb, vb)
	require.NoError(t, err)
	require.NoError(t, re.createUploadJob(vmb, vb, "clone", name))
	upload := completeJob(t, client, joblifecycle.Namespace, name)
	_, err = client.CoreV1().Pods(upload.Namespace).Create(t.Context(), resultPod(t, upload), metav1.CreateOptions{})
	require.NoError(t, err)
	require.ErrorIs(t, re.reconcileUpload(vmb, vb), engine.ErrRetryLater, "save the upload receipt")
	require.ErrorIs(t, re.reconcileUpload(vmb, vb), engine.ErrRetryLater, "create the tag Job")

	// A successful tag from another attempt cannot complete this upload.
	tagName := joblifecycle.Name(tagJobNamePrefix, vmb, *vb.Name)
	tag := completeJob(t, client, upload.Namespace, tagName)
	tag.Annotations[resticutil.AttemptAnnotation] = "another-attempt"
	_, err = client.BatchV1().Jobs(tag.Namespace).Update(t.Context(), tag, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, re.reconcileUpload(vmb, vb), "does not match the completed upload")
	require.Nil(t, vb.ReadyToUse)
}

func TestUntrustedUpload(t *testing.T) {
	for _, reason := range []string{"missing", "owner", "failed", "malformed", "wrong attempt", "conflicting"} {
		t.Run(reason, func(t *testing.T) {
			re, vmb, client := forgetFixture(t)
			vmb.DeletionTimestamp = nil
			vb := &vmb.Status.VolumeBackups[0]
			name, err := re.jobName(vmb, vb)
			require.NoError(t, err)
			require.NoError(t, re.createUploadJob(vmb, vb, "clone", name))
			job := forgetJob(t, client, joblifecycle.Namespace, name)
			pod := resultPod(t, job)
			exit := pod.Status.ContainerStatuses[0].State.Terminated
			create := func() {
				_, err := client.CoreV1().Pods(job.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			switch reason {
			case "owner":
				pod.OwnerReferences[0].UID = "other"
			case "failed":
				exit.ExitCode = 3
			case "malformed":
				exit.Message = "invalid"
			case "wrong attempt":
				exit.Message = strings.ReplaceAll(exit.Message, job.Annotations[resticutil.AttemptAnnotation], "wrong")
			case "conflicting":
				create()
				pod.Name = "other"
				exit.Message = strings.ReplaceAll(exit.Message, strings.Repeat("a", 64), strings.Repeat("b", 64))
			}
			if reason != "missing" {
				create()
			}
			job.Status.Succeeded = 1
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			_, err = client.BatchV1().Jobs(job.Namespace).UpdateStatus(context.Background(), job, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.ErrorContains(t, re.reconcileUpload(vmb, vb), "receipt")
			require.Nil(t, vb.ReadyToUse)
			require.Empty(t, forgetJob(t, client, job.Namespace, name).Annotations[resticutil.ReceiptAnnotation])
			// This upload has stopped. A lost receipt must not block other work.
			require.NoError(t, re.createCheckJob(vmb, vb, "other-check"))
			require.False(t, *forgetJob(t, client, job.Namespace, "other-check").Spec.Suspend)
		})
	}
}

func TestUploadRequiresPhase(t *testing.T) {
	re, vmb, client := forgetFixture(t)
	vmb.DeletionTimestamp = nil
	vb := &vmb.Status.VolumeBackups[0]
	name, err := re.jobName(vmb, vb)
	require.NoError(t, err)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: joblifecycle.Namespace, Labels: resticutil.JobLabels(nil)},
		Status: batchv1.JobStatus{
			Succeeded:  1,
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
		},
	}
	joblifecycle.Track(&job.ObjectMeta, vmb, vmBackupKind)
	jobs := client.BatchV1().Jobs(job.Namespace)
	_, err = jobs.Create(t.Context(), job, metav1.CreateOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, re.reconcileUpload(vmb, vb), "unexpected Restic upload phase")
	require.False(t, re.vmbo.GetVolBackupReadyToUse(vb))
}
