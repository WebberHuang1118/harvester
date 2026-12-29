package restic

import (
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	PhaseLabel = "harvesterhci.io/restic-phase"
	Upload     = "v1-upload"
	Tag        = "v1-tag"
	Forget     = "v1-forget"
	Check      = "v1-check"
	Restore    = "v1-restore"

	AttemptAnnotation = "harvesterhci.io/restic-attempt"
	ReceiptAnnotation = "harvesterhci.io/restic-receipt"
)

// Failed Pod counts can increase while a metadata Job is retrying.
func Failed(job *batchv1.Job) bool {
	return hasCondition(job, batchv1.JobFailed)
}

func Succeeded(job *batchv1.Job) bool {
	return hasCondition(job, batchv1.JobComplete)
}

func hasCondition(job *batchv1.Job, kind batchv1.JobConditionType) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == kind && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func attemptTag(attempt string) string {
	return "harvester-attempt=" + attempt
}

// UploadCommand publishes the receipt only after both the reader and Restic
// have succeeded. Filtering summaries as they arrive bounds progress buffering.
func UploadCommand(command, reader, filename string, tags []string, attempt, resultPath string) string {
	tags = append(append([]string{}, tags...), attemptTag(attempt))
	return fmt.Sprintf(`set -eo pipefail
receipt=$(%s | jq -cen --arg attempt %s '
    [inputs | select(.message_type == "summary") | .snapshot_id] |
    select(length == 1 and (.[0] | test("^[0-9a-f]{64}$"))) |
    {version: 1, attempt: $attempt, snapshotID: .[0]}')
printf '%%s\n' "$receipt" > %s`,
		upload(command, reader, filename, tags), shellQuote(attempt), shellQuote(resultPath))
}

// TagCommand can restart after Restic replaced the original snapshot. Probe
// before mutating, and verify even after exit zero (tag can ignore save errors).
// Both queries execute inside the same writer grant as the tag.
func TagCommand(command string, tags []string, attempt, snapshotID string) string {
	marker := attemptTag(attempt)
	query := "snapshots --json --tag=" + shellQuote(marker)
	expected := append(append([]string{}, tags...), marker)
	return fmt.Sprintf(`set -eo pipefail
SNAPSHOT=%s
probe() {
    snapshots=$( %s ) || return $?
    printf '%%s\n' "$snapshots" | jq -ers --arg id "$SNAPSHOT" --arg tags %s --arg complete %s '
        def completed: (.tags | index($complete)) != null;
        def valid: (.tags as $actual | all($tags | split(",")[]; . as $t | $actual | index($t) != null))
            and (.id | test("^[0-9a-f]{64}$"))
            and (.id == $id or (.original == $id and completed));
        (if length == 1 then .[0] else error("Invalid snapshots response") end) |
        if type != "array" or length == 0 or (all(.[]; valid) | not) then
            error("Missing or conflicting upload snapshot")
        elif (map(select(completed)) | length) == 1 then "complete"
        elif length == 1 and .[0].id == $id then "uploaded"
        else error("Ambiguous upload snapshots") end'
}
state=$(probe)
if [ "$state" = complete ]; then exit 0; fi
status=0
%s || status=$?
state=$(probe)
if [ "$state" = complete ]; then exit 0; fi
printf 'Completed snapshot %%s could not be verified\n' "$SNAPSHOT" >&2
if [ "$status" -ne 0 ]; then exit "$status"; fi
exit 1`,
		shellQuote(snapshotID), retryCommand(command, query),
		shellQuote(strings.Join(expected, ",")), shellQuote(CompleteTag),
		retryCommand(command, "tag --add "+CompleteTag+" \"$SNAPSHOT\""))
}
