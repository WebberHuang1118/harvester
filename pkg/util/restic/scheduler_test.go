package restic

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	harvesterv1 "github.com/harvester/harvester/pkg/apis/harvesterhci.io/v1beta1"
	backupcommon "github.com/harvester/harvester/pkg/backup/common"
	harvesterfake "github.com/harvester/harvester/pkg/generated/clientset/versioned/fake"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util/datamover"
	"github.com/harvester/harvester/pkg/util/fakeclients"
	"github.com/harvester/harvester/pkg/util/jobcredentials"
	"github.com/harvester/harvester/pkg/util/joblifecycle"
	"github.com/harvester/harvester/pkg/util/kopia"
)

func scheduledJob(phase, name string) *batchv1.Job {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: joblifecycle.Namespace, UID: types.UID(name),
			Labels:      JobLabels(map[string]string{PhaseLabel: phase}),
			Annotations: map[string]string{AttemptAnnotation: strings.TrimPrefix(name, "tag-")}},
		Spec: batchv1.JobSpec{Suspend: new(true)},
	}
	parent := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{
		Name: "vm", Namespace: "ns-" + name, UID: types.UID("parent-" + name),
	}}
	kind := datamover.BackupKind
	if phase == Restore {
		kind = datamover.RestoreKind
	}
	joblifecycle.Track(&job.ObjectMeta, parent, kind)
	job.Spec.Template.Labels = JobLabels(map[string]string{PhaseLabel: phase})
	return job
}

func testAdmission(t *testing.T, client *fake.Clientset, phase, name string) (bool, error) {
	t.Helper()
	job := scheduledJob(phase, name)
	_, err := client.BatchV1().Jobs(job.Namespace).Create(t.Context(), job, metav1.CreateOptions{})
	require.NoError(t, err)
	return NewScheduler(client, nil, nil).admit(job)
}

type dispatchFixture struct {
	scheduler   *Scheduler
	client      *harvesterfake.Clientset
	credentials jobcredentials.Client
}

func newDispatch(t *testing.T, limit int) *dispatchFixture {
	t.Helper()
	resetResticSettings(t)
	config := fmt.Sprintf(`{"restic":{"maxConcurrentJobs":%d}}`, limit)
	require.NoError(t, settings.ThirdPartyBackupConfigSet.Set(config))
	client := harvesterfake.NewSimpleClientset()
	return &dispatchFixture{
		scheduler: NewScheduler(fakeclients.KubernetesClient(client), nil, nil),
		client:    client,
		credentials: jobcredentials.Client{
			Jobs:    fakeclients.JobClient(client.BatchV1().Jobs),
			Secrets: fakeclients.SecretClient(client.CoreV1().Secrets),
		},
	}
}

func (f *dispatchFixture) add(t *testing.T, phase, name string) *batchv1.Job {
	t.Helper()
	job := scheduledJob(phase, name)
	job, err := f.credentials.Create(job)
	require.NoError(t, err)
	return job
}

func (f *dispatchFixture) resume(job *batchv1.Job) error {
	return f.scheduler.Ensure(f.credentials, job, func() (map[string][]byte, error) {
		return map[string][]byte{"password": []byte("test")}, nil
	})
}

func (f *dispatchFixture) get(t *testing.T, job *batchv1.Job) *batchv1.Job {
	t.Helper()
	current, err := f.credentials.Jobs.Get(job.Namespace, job.Name, metav1.GetOptions{})
	require.NoError(t, err)
	return current
}

func (f *dispatchFixture) check(t *testing.T, job *batchv1.Job, wantRunning bool) {
	t.Helper()
	require.NoError(t, f.resume(f.get(t, job)))
	require.Equal(t, wantRunning, !*f.get(t, job).Spec.Suspend, job.Name)
}

func (f *dispatchFixture) finish(t *testing.T, job *batchv1.Job) {
	t.Helper()
	current := f.get(t, job)
	require.False(t, *current.Spec.Suspend)
	current.Status.Succeeded = 1
	current.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	_, err := f.client.BatchV1().Jobs(job.Namespace).UpdateStatus(t.Context(), current, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func (f *dispatchFixture) start(job *batchv1.Job) error {
	return f.scheduler.Start(f.credentials, job, map[string][]byte{"password": []byte("test")})
}

func (f *dispatchFixture) retryLater(t *testing.T, job *batchv1.Job) {
	t.Helper()
	require.ErrorIs(t, f.start(job), datamover.ErrPending)
	_, err := f.credentials.Jobs.Get(job.Namespace, job.Name, metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
	_, err = f.credentials.Secrets.Get(job.Namespace, jobcredentials.Name(job.Name), metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestWriterBarrier(t *testing.T) {
	for _, limit := range []int{0, 1, 5} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			f := newDispatch(t, limit)
			first := scheduledJob(Upload, "first")
			second := scheduledJob(Restore, "second")
			require.NoError(t, f.start(first))
			if limit == 1 {
				f.retryLater(t, second)
			} else {
				require.NoError(t, f.start(second))
			}

			// The first writer must register even if all reader slots are full.
			writer := scheduledJob(Tag, "tag-a")
			require.NoError(t, f.start(writer))
			require.True(t, *f.get(t, writer).Spec.Suspend)
			f.scheduler = NewScheduler(f.scheduler.Client, nil, nil)
			waiting, err := f.scheduler.WaitingWriter(t.Context())
			require.NoError(t, err)
			require.NotNil(t, waiting)
			require.Equal(t, writer.UID, waiting.UID)
			next := scheduledJob(Forget, "forget")
			reader := scheduledJob(Check, "later")
			f.retryLater(t, next)
			f.retryLater(t, reader)

			f.finish(t, first)
			if limit != 1 {
				f.check(t, writer, false)
				f.retryLater(t, reader)
				f.finish(t, second)
			}
			f.check(t, writer, true)
			f.retryLater(t, reader)
			f.retryLater(t, next)
			f.finish(t, writer)

			// Reconciliation order decides who gets the next turn.
			require.NoError(t, f.start(reader))
			require.False(t, *f.get(t, reader).Spec.Suspend)
			require.NoError(t, f.start(next))
			require.True(t, *f.get(t, next).Spec.Suspend)
			f.finish(t, reader)
			f.check(t, next, true)
		})
	}
}

func TestDispatchConcurrentRequests(t *testing.T) {
	for _, phase := range []string{Check, Forget} {
		t.Run(phase, func(t *testing.T) {
			f := newDispatch(t, 1)
			if phase == Forget {
				require.NoError(t, f.start(scheduledJob(Restore, "active")))
			}
			results := make(chan error, 2)
			for _, name := range []string{"a", "b"} {
				go func() { results <- f.start(scheduledJob(phase, name)) }()
			}
			first, second := <-results, <-results
			if first != nil {
				first, second = second, first
			}
			require.NoError(t, first)
			require.ErrorIs(t, second, datamover.ErrPending)
			jobs, err := f.scheduler.listJobs(t.Context())
			require.NoError(t, err)
			if phase == Forget {
				require.Len(t, jobs, 2)
				require.NotNil(t, waitingWriter(jobs))
				return
			}
			require.Len(t, jobs, 1)
			require.False(t, *jobs[0].Spec.Suspend)
		})
	}
}

func TestWriterFailure(t *testing.T) {
	f := newDispatch(t, 1)
	writer := scheduledJob(Forget, "forget")
	require.NoError(t, f.start(writer))
	writer = f.get(t, writer)
	require.False(t, *writer.Spec.Suspend)
	jobs := f.client.BatchV1().Jobs(writer.Namespace)
	writer.Status.Failed = 1
	_, err := jobs.UpdateStatus(t.Context(), writer, metav1.UpdateOptions{})
	require.NoError(t, err)
	reader := scheduledJob(Restore, "restore")
	f.retryLater(t, reader)

	pod := resticPod("terminating", "node1", corev1.PodRunning)
	pod.Labels[PhaseLabel] = Forget
	pod.DeletionTimestamp = new(metav1.Now())
	pods := f.client.CoreV1().Pods(pod.Namespace)
	_, err = pods.Create(t.Context(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	writer.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	_, err = jobs.UpdateStatus(t.Context(), writer, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.retryLater(t, reader)
	require.NoError(t, pods.Delete(t.Context(), pod.Name, metav1.DeleteOptions{}))
	require.NoError(t, f.start(reader))
	require.False(t, *f.get(t, reader).Spec.Suspend)
}

func TestDispatchOnlyRestic(t *testing.T) {
	f := newDispatch(t, 1)
	labels := map[string]string{kopia.LabelKopiaJob: kopia.LabelValueTrue}
	other := scheduledJob(Forget, "kopia-maintenance")
	other.Labels = labels
	other.Spec.Template.Labels = labels
	require.NoError(t, f.client.Tracker().Add(other))
	pod := resticPod("kopia-upload", "node1", corev1.PodRunning)
	pod.Labels = labels
	require.NoError(t, f.client.Tracker().Add(pod))
	active := scheduledJob(Check, "unrelated")
	active.Labels = nil
	active.Spec.Template.Labels = nil
	active.Spec.Suspend = new(false)
	require.NoError(t, f.client.Tracker().Add(active))

	reader := f.add(t, Restore, "restore")
	f.check(t, reader, true)
	f.finish(t, reader)
	writer := f.add(t, Forget, "forget")
	f.check(t, writer, true)
	require.Equal(t, other, f.get(t, other))
}

func TestDispatchSingleSlot(t *testing.T) {
	f := newDispatch(t, 1)
	backup := f.add(t, Upload, "upload")
	restore := f.add(t, Restore, "restore")
	results := make(chan error, 2)
	for _, job := range []*batchv1.Job{backup, restore} {
		go func() { results <- f.resume(job) }()
	}
	require.NoError(t, <-results)
	require.NoError(t, <-results)
	require.NotEqual(t, *f.get(t, backup).Spec.Suspend, *f.get(t, restore).Spec.Suspend)
}

func TestDispatchTimeout(t *testing.T) {
	f := newDispatch(t, 1)
	reader := f.add(t, Restore, "restore")
	timeout := true
	f.client.PrependReactor("update", "jobs", func(action clienttesting.Action) (bool, runtime.Object, error) {
		job := action.(clienttesting.UpdateAction).GetObject().(*batchv1.Job)
		if !timeout || job.UID != reader.UID || *job.Spec.Suspend {
			return false, nil, nil
		}
		timeout = false
		return true, nil, apierrors.NewTimeoutError("resume timed out", 1)
	})
	require.True(t, apierrors.IsTimeout(f.resume(reader)))

	// The timed-out update never reached Kubernetes. The writer can start
	// without rewriting the suspended reader, which retries on reconciliation.
	writer := f.add(t, Forget, "forget")
	f.check(t, writer, true)
	require.Equal(t, reader, f.get(t, reader))
	f.check(t, reader, false)
	f.finish(t, writer)
	f.check(t, reader, true)
}

func TestScheduleConflict(t *testing.T) {
	f := newDispatch(t, 1)
	reader := f.add(t, Restore, "dump")
	conflict := true
	f.client.PrependReactor("update", "jobs", func(action clienttesting.Action) (bool, runtime.Object, error) {
		job := action.(clienttesting.UpdateAction).GetObject().(*batchv1.Job)
		if !conflict || *job.Spec.Suspend {
			return false, nil, nil
		}
		conflict = false
		// A writer registers between the scan and the update.
		require.NoError(t, f.client.Tracker().Add(scheduledJob(Forget, "delete")))
		return true, nil, apierrors.NewConflict(batchv1.Resource("jobs"), job.Name, errors.New("writer arrived"))
	})
	f.check(t, reader, false)
	require.False(t, conflict)
}

func TestAdmitRequiresPhase(t *testing.T) {
	for _, tc := range []struct{ name, phase, template string }{
		{"missing phase", "", ""},
		{"missing template phase", Upload, ""},
		{"different phases", Upload, Tag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := scheduledJob(tc.phase, "upload")
			job.Spec.Template.Labels[PhaseLabel] = tc.template
			client := fake.NewSimpleClientset(job)
			allowed, err := NewScheduler(client, nil, nil).admit(job)
			require.ErrorContains(t, err, "phase")
			require.False(t, allowed)
			require.Empty(t, client.Actions())
		})
	}
}

func TestAdmitRechecksParent(t *testing.T) {
	resetResticSettings(t)
	job := scheduledJob(Upload, "upload")
	parent := &harvesterv1.VirtualMachineBackup{ObjectMeta: metav1.ObjectMeta{
		Name: "vm", Namespace: "tenant", UID: "original",
	}}
	joblifecycle.Track(&job.ObjectMeta, parent, datamover.BackupKind)
	client := fake.NewSimpleClientset(job)
	hv := harvesterfake.NewSimpleClientset(parent)
	backups := fakeclients.VMBackupClient(hv.HarvesterhciV1beta1().VirtualMachineBackups)
	s := NewScheduler(client, backups, nil)
	// Cancellation can race the scan. The second parent check must
	// prevent the Job from resuming.
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		canceled := parent.DeepCopy()
		canceled.DeletionTimestamp = new(metav1.Now())
		_, err := s.Backups.Update(canceled)
		require.NoError(t, err)
		return false, nil, nil
	})
	granted, err := s.admit(job)
	require.ErrorIs(t, err, datamover.ErrPending)
	require.False(t, granted)
}

func TestForgetParent(t *testing.T) {
	job := scheduledJob(Forget, "delete")
	parent := &harvesterv1.VirtualMachineBackup{ObjectMeta: metav1.ObjectMeta{
		Name: "vm", Namespace: "tenant", UID: "original",
	}}
	joblifecycle.Track(&job.ObjectMeta, parent, datamover.BackupKind)
	hv := harvesterfake.NewSimpleClientset(parent)
	backups := fakeclients.VMBackupClient(hv.HarvesterhciV1beta1().VirtualMachineBackups)
	s := NewScheduler(nil, backups, nil)
	require.ErrorIs(t, s.validateParent(job), datamover.ErrPending)

	parent.DeletionTimestamp = new(metav1.Now())
	_, err := s.Backups.Update(parent)
	require.NoError(t, err)
	require.NoError(t, s.validateParent(job))

	parent.Annotations = map[string]string{backupcommon.SkipAnnotation: "true"}
	_, err = s.Backups.Update(parent)
	require.NoError(t, err)
	require.ErrorIs(t, s.validateParent(job), datamover.ErrPending)
}

type restoreLookup struct {
	ctlharvesterv1.VirtualMachineRestoreClient
	parent *harvesterv1.VirtualMachineRestore
}

func (r restoreLookup) Get(_, _ string, _ metav1.GetOptions) (*harvesterv1.VirtualMachineRestore, error) {
	return r.parent, nil
}

func TestRestoreParent(t *testing.T) {
	job := scheduledJob(Restore, "dump")
	parent := &harvesterv1.VirtualMachineRestore{ObjectMeta: metav1.ObjectMeta{
		Name: "vm", Namespace: "tenant", UID: "original",
	}}
	joblifecycle.Track(&job.ObjectMeta, parent, datamover.RestoreKind)
	s := NewScheduler(nil, nil, restoreLookup{parent: parent})
	require.NoError(t, s.validateParent(job))

	parent.UID = "replacement"
	require.ErrorContains(t, s.validateParent(job), "does not belong")
	parent.UID = "original"
	parent.Status.Complete = new(true)
	require.ErrorIs(t, s.validateParent(job), datamover.ErrPending)
}

func TestWriterCancellation(t *testing.T) {
	f := newDispatch(t, 5)
	active := f.add(t, Restore, "dump")
	f.check(t, active, true)
	writer := f.add(t, Forget, "forget")
	f.scheduler = NewScheduler(f.scheduler.Client, nil, nil)
	f.check(t, writer, false)
	require.NoError(t, f.credentials.Jobs.Delete(writer.Namespace, writer.Name, nil))
	f.check(t, f.add(t, Check, "next"), true)
}

func TestUnavailableWriterReleasesBarrier(t *testing.T) {
	const key = "harvesterhci.io/restic-writer-unavailable"
	f := newDispatch(t, 0)
	upload := f.add(t, Upload, "a")
	f.check(t, upload, true)
	f.finish(t, upload)
	tag := f.add(t, Tag, "tag-a")
	reader := f.add(t, Restore, "reader")
	f.check(t, reader, false)
	invalid := errors.New("invalid credentials")
	err := f.scheduler.Ensure(f.credentials, tag, func() (map[string][]byte, error) { return nil, invalid })
	require.ErrorIs(t, err, invalid)
	current := f.get(t, tag)
	require.True(t, *current.Spec.Suspend)
	require.Equal(t, "true", current.Annotations[key])
	f.check(t, reader, true)
	// A repaired writer must not displace a writer that registered meanwhile.
	writer := scheduledJob(Forget, "forget")
	later := scheduledJob(Check, "later")
	require.NoError(t, f.start(writer))
	require.ErrorIs(t, f.resume(f.get(t, tag)), datamover.ErrPending)
	f.retryLater(t, later)
	f.finish(t, reader)
	f.check(t, writer, true)
	require.ErrorIs(t, f.resume(f.get(t, tag)), datamover.ErrPending)
	require.Equal(t, "true", f.get(t, tag).Annotations[key])
	f.retryLater(t, later)
	f.finish(t, writer)

	// The reader retries first. The repaired writer must wait for it to drain.
	require.NoError(t, f.start(later))
	f.check(t, tag, false)
	require.NotContains(t, f.get(t, tag).Annotations, key)
	f.finish(t, later)
	f.check(t, tag, true)
}

func TestTerminatingPodHoldsSlot(t *testing.T) {
	f := newDispatch(t, 1)
	job := scheduledJob(Restore, "old")
	owner := metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: job.Namespace, Labels: job.Labels,
			OwnerReferences: []metav1.OwnerReference{*owner}, DeletionTimestamp: new(metav1.Now())},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	pods := f.client.CoreV1().Pods(job.Namespace)
	_, err := pods.Create(t.Context(), pod, metav1.CreateOptions{})
	require.NoError(t, err)
	f.retryLater(t, scheduledJob(Check, "check"))
	writer := scheduledJob(Forget, "delete")
	require.NoError(t, f.start(writer))
	require.True(t, *f.get(t, writer).Spec.Suspend)
	require.NoError(t, pods.Delete(t.Context(), pod.Name, metav1.DeleteOptions{}))
	f.check(t, writer, true)
}

func TestCapacityCountsOneSlotPerManagedJob(t *testing.T) {
	check := scheduledJob(Check, "active")
	check.Spec.Suspend = new(false)
	owner := metav1.NewControllerRef(check, batchv1.SchemeGroupVersion.WithKind("Job"))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "active", Namespace: check.Namespace, Labels: check.Labels,
			OwnerReferences: []metav1.OwnerReference{*owner}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	unmanaged := resticPod("unmanaged", "node1", corev1.PodRunning)
	reader := scheduledJob(Upload, "last-slot")
	jobs := []batchv1.Job{*check, *reader}
	pods := []corev1.Pod{*pod, *pod, *unmanaged}
	active, writing := activeJobs(jobs, pods)
	require.Equal(t, 2, active)
	require.False(t, writing)
}
