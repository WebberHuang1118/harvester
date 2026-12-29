package restic

import (
	"context"
	"errors"
	"fmt"
	"sync"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	backupcommon "github.com/harvester/harvester/pkg/backup/common"
	ctlharvesterv1 "github.com/harvester/harvester/pkg/generated/controllers/harvesterhci.io/v1beta1"
	restorecommon "github.com/harvester/harvester/pkg/restore/common"
	"github.com/harvester/harvester/pkg/settings"
	"github.com/harvester/harvester/pkg/util/datamover"
	"github.com/harvester/harvester/pkg/util/jobcredentials"
	"github.com/harvester/harvester/pkg/util/joblifecycle"
)

const (
	jobSelector                 = LabelResticJob + "=" + LabelValueTrue
	writerUnavailableAnnotation = "harvesterhci.io/restic-writer-unavailable"
)

// Restic backup and restore share one scheduler under the elected master controller.
type Scheduler struct {
	Client   kubernetes.Interface
	Backups  ctlharvesterv1.VirtualMachineBackupClient
	Restores ctlharvesterv1.VirtualMachineRestoreClient

	mu sync.Mutex
}

func NewScheduler(
	client kubernetes.Interface,
	backups ctlharvesterv1.VirtualMachineBackupClient,
	restores ctlharvesterv1.VirtualMachineRestoreClient,
) *Scheduler {
	return &Scheduler{Client: client, Backups: backups, Restores: restores}
}

// Start serializes admission through creation and resume. A timed-out resume
// can still take effect after the next admission check.
func (s *Scheduler) Start(c jobcredentials.Client, job *batchv1.Job, data map[string][]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.checkCapacity(job); err != nil {
		return err
	}
	created, err := c.Create(job)
	if err != nil {
		return err
	}
	return s.prepare(c, created, func() (map[string][]byte, error) { return data, nil })
}

// Ensure repairs credentials. Only suspended Jobs need admission.
func (s *Scheduler) Ensure(c jobcredentials.Client, job *batchv1.Job, data func() (map[string][]byte, error)) error {
	if ptr.Deref(job.Spec.Suspend, false) {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	return s.prepare(c, job, data)
}

func (s *Scheduler) prepare(c jobcredentials.Client, job *batchv1.Job, data func() (map[string][]byte, error)) error {
	resume, err := c.Prepare(job, data)
	if err != nil {
		return s.MarkWriterUnavailable(job, err)
	}
	if !resume {
		return nil
	}

	job, err = s.recoverWriter(c, job)
	if err != nil {
		return err
	}
	if err := c.Resume(job, s.admit); err != nil {
		return s.MarkWriterUnavailable(job, err)
	}
	return nil
}

// A repaired writer must yield to any writer that registered while it was unavailable.
func (s *Scheduler) recoverWriter(c jobcredentials.Client, job *batchv1.Job) (*batchv1.Job, error) {
	if job.Annotations[writerUnavailableAnnotation] == "" {
		return job, nil
	}
	if err := s.checkCapacity(job); err != nil {
		return nil, err
	}
	updated := job.DeepCopy()
	delete(updated.Annotations, writerUnavailableAnnotation)
	return c.Jobs.Update(updated)
}

// MarkWriterUnavailable releases the barrier when a suspended writer cannot run.
// Updating the annotation also invalidates any resume using the old resource version.
func (s *Scheduler) MarkWriterUnavailable(job *batchv1.Job, cause error) error {
	if job.Annotations[writerUnavailableAnnotation] != "" || job.DeletionTimestamp != nil {
		return cause
	}
	if !isWriter(job.Labels[PhaseLabel]) || !ptr.Deref(job.Spec.Suspend, false) {
		return cause
	}
	if datamover.IsTransient(cause) || errors.Is(cause, datamover.ErrPending) {
		return cause
	}
	updated := job.DeepCopy()
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[writerUnavailableAnnotation] = "true"
	_, err := s.Client.BatchV1().Jobs(job.Namespace).Update(context.Background(), updated, metav1.UpdateOptions{})
	return errors.Join(cause, err)
}

// Resume reloads the Job and repeats the whole decision on a conflict.
func (s *Scheduler) admit(job *batchv1.Job) (bool, error) {
	if job.Namespace != joblifecycle.Namespace || job.Labels[LabelResticJob] != LabelValueTrue ||
		job.Spec.Template.Labels[LabelResticJob] != LabelValueTrue {
		return false, fmt.Errorf("unexpected namespace or Restic label for Job %s", job.Name)
	}
	if job.Spec.Template.Labels[PhaseLabel] != job.Labels[PhaseLabel] {
		return false, fmt.Errorf("phase of Restic Job %s does not match its template", job.Name)
	}
	if err := s.validateParent(job); err != nil {
		return false, err
	}
	state, err := s.scan()
	if err != nil {
		return false, err
	}
	if !state.canResume(job) {
		return false, nil
	}
	// Cancellation can race the live scan. Resume uses the Job's resource
	// version, so any concurrent change forces a fresh admission decision.
	if err := s.validateParent(job); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Scheduler) validateParent(job *batchv1.Job) error {
	namespace := job.Annotations[joblifecycle.AnnotationParentNamespace]
	name := job.Annotations[joblifecycle.AnnotationParentName]
	kind := job.Labels[joblifecycle.LabelParentKind]
	var parent metav1.Object
	var err error
	switch kind {
	case datamover.BackupKind:
		parent, err = s.validateBackup(job, namespace, name)
	case datamover.RestoreKind:
		parent, err = s.validateRestore(job, namespace, name)
	default:
		return fmt.Errorf("unexpected parent of Restic Job %s", job.Name)
	}
	if err != nil || parent == nil {
		return err
	}
	if err := joblifecycle.ValidateJob(parent, kind, job); err != nil {
		return err
	}
	deleting := parent.GetDeletionTimestamp() != nil
	forget := job.Labels[PhaseLabel] == Forget
	if deleting != forget {
		return datamover.ErrPending
	}
	return nil
}

func (s *Scheduler) validateBackup(job *batchv1.Job, namespace, name string) (metav1.Object, error) {
	phase := job.Labels[PhaseLabel]
	switch phase {
	case Upload, Check, Tag, Forget:
	default:
		return nil, fmt.Errorf("unknown Restic backup phase for %s", job.Name)
	}
	if s.Backups == nil {
		return nil, nil
	}
	backup, err := s.Backups.Get(namespace, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if phase == Forget && backupcommon.CleanupRecorded(backupcommon.NewVMBackupReader(), backup) {
		return nil, datamover.ErrPending
	}
	return backup, nil
}

func (s *Scheduler) validateRestore(job *batchv1.Job, namespace, name string) (metav1.Object, error) {
	phase := job.Labels[PhaseLabel]
	if phase != Check && phase != Restore {
		return nil, fmt.Errorf("unknown Restic restore phase for %s", job.Name)
	}
	if s.Restores == nil {
		return nil, nil
	}
	restore, err := s.Restores.Get(namespace, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	reader := restorecommon.NewVMRestoreReader()
	if reader.IsComplete(restore) || reader.IsFailed(restore) {
		return nil, datamover.ErrPending
	}
	return restore, nil
}

// The first writer may register even when all reader slots are occupied.
// Other requests retry through the owning controller without creating a Job.
func (s *Scheduler) checkCapacity(job *batchv1.Job) error {
	state, err := s.scan()
	if err != nil {
		return err
	}
	if state.writing || state.waiting != nil || (state.full && !isWriter(job.Labels[PhaseLabel])) {
		return datamover.ErrPending
	}
	return nil
}

type activity struct {
	active  int
	full    bool
	writing bool
	waiting *batchv1.Job
}

func (state activity) canResume(job *batchv1.Job) bool {
	if state.writing {
		return false
	}
	if isWriter(job.Labels[PhaseLabel]) {
		return state.active == 0 && state.waiting != nil && state.waiting.UID == job.UID
	}
	return state.waiting == nil && !state.full
}

func (s *Scheduler) scan() (activity, error) {
	config, err := settings.GetThirdPartyBackupConfig()
	if err != nil {
		return activity{}, err
	}
	ctx := context.Background()
	jobs, err := s.listJobs(ctx)
	if err != nil {
		return activity{}, err
	}
	opts := metav1.ListOptions{LabelSelector: jobSelector}
	pods, err := s.Client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, opts)
	if err != nil {
		return activity{}, err
	}
	limit := config.Restic.MaxConcurrentJobs
	active, writing := activeJobs(jobs, pods.Items)
	return activity{
		active:  active,
		full:    limit > 0 && active >= limit,
		writing: writing,
		waiting: waitingWriter(jobs),
	}, nil
}

// WaitingWriter lets the backup controller wake the owner when a reader stops.
func (s *Scheduler) WaitingWriter(ctx context.Context) (*batchv1.Job, error) {
	jobs, err := s.listJobs(ctx)
	if err != nil {
		return nil, err
	}
	return waitingWriter(jobs), nil
}

func (s *Scheduler) listJobs(ctx context.Context) ([]batchv1.Job, error) {
	opts := metav1.ListOptions{LabelSelector: jobSelector}
	jobs, err := s.Client.BatchV1().Jobs(joblifecycle.Namespace).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	return jobs.Items, nil
}

func isWriter(phase string) bool {
	return phase == Tag || phase == Forget
}

// The suspended tag or forget Job is the barrier. A completed upload is
// only a checkpoint until its controller requests a tag.
func waitingWriter(jobs []batchv1.Job) *batchv1.Job {
	for i := range jobs {
		job := &jobs[i]
		if !isWriter(job.Labels[PhaseLabel]) || !ptr.Deref(job.Spec.Suspend, false) {
			continue
		}
		if job.DeletionTimestamp != nil || job.Annotations[writerUnavailableAnnotation] != "" {
			continue
		}
		if !Failed(job) && !Succeeded(job) {
			return job
		}
	}
	return nil
}

// Unsuspended Jobs hold a slot before Pod creation and through Pod retries.
// A terminating Pod can outlive its Job. Count each managed Job only once.
func activeJobs(jobs []batchv1.Job, pods []corev1.Pod) (int, bool) {
	running := make(map[types.UID]bool)
	writing := false
	for i := range jobs {
		job := &jobs[i]
		if Succeeded(job) || Failed(job) || ptr.Deref(job.Spec.Suspend, false) {
			continue
		}
		running[job.UID] = true
		writing = writing || isWriter(job.Labels[PhaseLabel])
	}
	unmanaged := 0
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			continue
		}
		writing = writing || isWriter(pod.Labels[PhaseLabel])
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "Job" || pod.Namespace != joblifecycle.Namespace {
			unmanaged++
			continue
		}
		running[owner.UID] = true
	}
	return len(running) + unmanaged, writing
}
