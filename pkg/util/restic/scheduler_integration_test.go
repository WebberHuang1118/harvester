package restic

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/generated/clientset/versioned"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util/datamover"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/harvester/harvester/pkg/util/jobcredentials"
	"github.com/harvester/harvester/pkg/util/joblifecycle"
)

// Run only in an isolated cluster with the Harvester backup CRD and no controllers.
func TestKubernetesDispatch(t *testing.T) {
	path := os.Getenv("HARVESTER_RESTIC_TEST_KUBECONFIG")
	if path == "" {
		t.Skip("set HARVESTER_RESTIC_TEST_KUBECONFIG to a disposable cluster")
	}
	resetResticSettings(t)
	require.NoError(t, settings.ThirdPartyBackupConfigSet.Set(`{"restic":{"maxConcurrentJobs":1}}`))
	config, err := clientcmd.BuildConfigFromFlags("", path)
	require.NoError(t, err)
	config.QPS, config.Burst = 50, 100
	client, err := kubernetes.NewForConfig(config)
	require.NoError(t, err)
	hv, err := versioned.NewForConfig(config)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	ns := joblifecycle.Namespace
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	_, err = client.CoreV1().Namespaces().Create(ctx, namespace, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
	maps := client.CoreV1().ConfigMaps(ns)
	_, err = maps.Get(ctx, "harvester-restic-schedule", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "requires a cluster without a Restic scheduler")
	backups := fakeclients.VMBackupClient(hv.HarvesterhciV1beta1().VirtualMachineBackups)
	parent, err := backups.Create(&harvesterv1.VirtualMachineBackup{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "scheduler-", Namespace: "default"},
		Spec: harvesterv1.VirtualMachineBackupSpec{Type: harvesterv1.Restic,
			Source: corev1.TypedLocalObjectReference{APIGroup: new("kubevirt.io"), Kind: "VirtualMachine", Name: "vm"}},
	})
	require.NoError(t, err)
	s := NewScheduler(client, backups, nil)
	jobs := fakeclients.JobClient(hv.BatchV1().Jobs)
	credentials := jobcredentials.Client{Jobs: jobs, Secrets: fakeclients.SecretClient(hv.CoreV1().Secrets)}
	t.Cleanup(func() {
		require.NoError(t, joblifecycle.DeleteJobs(jobs, parent, datamover.BackupKind))
		require.NoError(t, backups.Delete(parent.Namespace, parent.Name, &metav1.DeleteOptions{}))
	})
	newJob := func(phase, volume string) *batchv1.Job {
		t.Helper()
		name := joblifecycle.Name("restic-test", parent, volume)
		job := scheduledJob(phase, name)
		job.UID = ""
		// Hold the job before Pod creation until the test explicitly allows it.
		job.Spec.Parallelism = new(int32(0))
		joblifecycle.Track(&job.ObjectMeta, parent, datamover.BackupKind)
		job.Spec.Template.Spec = corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{
			Name: "check", Image: "busybox:1.37.0", Command: []string{"sh", "-c", `test "$PASSWORD" = expected`},
			Env: []corev1.EnvVar{{Name: "PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: jobcredentials.Name(name)}, Key: "password",
			}}}},
		}}}
		return job
	}
	create := func(phase, volume string) *batchv1.Job {
		t.Helper()
		created, err := credentials.Create(newJob(phase, volume))
		require.NoError(t, err)
		return created
	}
	get := func(job *batchv1.Job) *batchv1.Job {
		current, err := jobs.Get(ns, job.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return current
	}
	resume := func(job *batchv1.Job) error {
		return s.Ensure(credentials, job, func() (map[string][]byte, error) {
			return map[string][]byte{"password": []byte("expected")}, nil
		})
	}
	ensure := func(job *batchv1.Job) {
		t.Helper()
		require.NoError(t, resume(get(job)))
	}
	finish := func(job *batchv1.Job) {
		t.Helper()
		require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := get(job)
			current.Spec.Parallelism = new(int32(1))
			_, err := jobs.Update(current)
			return err
		}))
		require.NoError(t, wait.PollUntilContextCancel(ctx, 250*time.Millisecond, true, func(context.Context) (bool, error) {
			ensure(job)
			return Succeeded(get(job)), nil
		}))
	}
	blocked := func(job *batchv1.Job) {
		t.Helper()
		ensure(job)
		require.True(t, *get(job).Spec.Suspend)
		selector := batchv1.ControllerUidLabel + "=" + string(job.UID)
		pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
		require.NoError(t, err)
		require.Empty(t, pods.Items)
	}
	a, b := create(Check, "a"), create(Check, "b")
	// Race two real resume writes. A new leader must see the running Job,
	// including the interval before Kubernetes creates its Pod.
	results := make(chan error, 2)
	for _, job := range []*batchv1.Job{a, b} {
		go func() { results <- resume(job) }()
	}
	require.NoError(t, <-results)
	require.NoError(t, <-results)
	first, second := get(a), get(b)
	require.NotEqual(t, *first.Spec.Suspend, *second.Spec.Suspend)
	if *first.Spec.Suspend {
		first, second = second, first
	}
	s = NewScheduler(client, backups, nil)
	data := map[string][]byte{"password": []byte("expected")}
	tag := newJob(Tag, "tag")
	require.NoError(t, s.Start(credentials, tag, data))
	tag = get(tag)
	blocked(tag)
	blocked(second)
	later := newJob(Check, "later")
	require.ErrorIs(t, s.Start(credentials, later, data), datamover.ErrPending)
	_, err = jobs.Get(ns, later.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = client.CoreV1().Secrets(ns).Get(ctx, jobcredentials.Name(later.Name), metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	require.NoError(t, client.CoreV1().Secrets(ns).Delete(ctx, jobcredentials.Name(tag.Name), metav1.DeleteOptions{}))
	finish(first)
	blocked(second)
	ensure(tag)
	require.False(t, *get(tag).Spec.Suspend)
	s = NewScheduler(client, backups, nil)
	blocked(second)
	require.ErrorIs(t, s.Start(credentials, later, data), datamover.ErrPending)
	finish(tag)
	finish(second)
	require.NoError(t, s.Start(credentials, later, data))
	require.False(t, *get(later).Spec.Suspend)
	finish(later)

	_, err = maps.Get(ctx, "harvester-restic-schedule", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}
