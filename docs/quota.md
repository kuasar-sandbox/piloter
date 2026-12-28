# Planning WorkerSet quota

Install the WorkerSet CRD and operator Role with the controller. The Role needs
`list` on ResourceQuotas in the managed namespace. Pilot reads quota usage
during group preflight and again before each planned disruption. A missing
usage report or insufficient headroom blocks the affected plan. Inspect the
WorkerSet Ready condition for the quota, resource, usage and additional demand.

A dry-run checks one admission request. Multiple dry-runs can all see the same
free slot. Pilot also adds up changes against each unscoped namespace quota.
An existing Pod and its runtime Secret are retained for online changes. A
Service annotation change still creates a revision and may need two snapshot
Secrets. Pod replacements still require individual creation dry-runs.

Pod budgets use the admitted requests and limits, including admission defaults,
restartable init containers, the highest init stage and applicable overhead.
New ordinals consume the full amount. For replacements, each completed step
contributes the difference between the old and new Pod costs. The next
dry-run still takes place alongside its source. For example, replacing
three one-CPU Pods with three three-CPU Pods requires nine CPUs at steady
state and ten at the final pre-drain dry-run. A six-CPU quota admits each
initial dry-run individually but blocks the aggregate plan before disruption.

| Action | Additional retained resources |
| --- | --- |
| New revision | Missing site and input Secrets, one ControllerRevision |
| First generation | PVC, key Secret, volume binding and first grant ConfigMaps |
| Generation switch | First-generation costs plus a retirement ConfigMap for the source |
| Remove an authorized Worker | One retirement ConfigMap |

Storage is budgeted by claim count and requested bytes, both overall and
by admitted StorageClass. Retained generations remain in current usage.
A forward switch includes room to return to the last stable revision on
fresh data, including Workers already switched. A return to the still-current
or immediately preceding stable revision (`status.previousRevision`) counts
the return itself. Older groups lacking the previous revision use the
conservative forward check until the next complete transition.

For example, two Workers starting with one claim each need four additional
claims for a complete image change and return. A limit of six suffices in
an otherwise empty namespace. Another retained claim raises the requirement
to seven. Reverting an ungranted attempt can reuse its verified source and
does not consume another data generation.

These checks do not reserve capacity. Other workloads can consume quota,
and admission policies can change. Scoped quotas, custom admission,
scheduler capacity and physical provisioning still depend on individual
admission and live execution. If a quota changes after a startup grant,
restore the required headroom so the operator can finish writing receipts.
Keep protected grants and retained data intact throughout recovery.

Run the isolated API-server regression suite with
`PILOT_SUITE=budget test/setup.sh ./bin/pilot-ctl`.

After binding, Pilot checks quota again for the remaining receipts before issuing
a first permit. While WaitingForReceipts, an ungranted candidate can still be
cancelled. If a write fails after authorization, status.permitIssued and
status.receiptPending are both true. Restore quota or resolve the conflicting
record with the storage administrator. The controller retries the same receipts
before processing a different intent. Never clear a Pod grant to force reversal.

After full retirement, `status.fromZero` keeps the historical current revision
available for inspection without reserving return volumes for retired members.
The next successful group convergence clears that marker. A new generation
on scale-out never adopts any of the historical claims.
