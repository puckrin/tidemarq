import { useState } from 'react'
import { Square, Play, Trash2, Pencil, FileCheck, FileCog, FileX, History, ShieldCheck } from 'lucide-react'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { ApiError, getJob, listMounts, runJob, verifyJob, pauseJob, resumeJob, deleteJob, listQuarantine, listConflicts, listVersionsByJob, restoreVersion } from '../api/client'
import { QuarantineCard } from '../components/QuarantineCard'
import { ConflictCard } from '../components/ConflictCard'
import { Badge } from '../components/Badge'
import { StatusBadge, ModePill } from '../components/JobFormatters'
import { pathLabel } from '../components/pathLabel'
import { Button } from '../components/Button'
import { Card, CardHeader } from '../components/Card'
import { ProgressBar } from '../components/ProgressBar'
import { Modal } from '../components/Modal'
import { useToast } from '../components/Toast'
import { useJobProgress } from '../store/jobProgress'
import type { View } from '../components/Sidebar'

interface Props { jobId: number; onNav: (v: View, id?: number) => void }


function fmtDate(d: string | null) {
  if (!d) return '—'
  return new Date(d).toLocaleString()
}

function fmtBytes(b: number) {
  if (b < 1024) return `${b} B`
  if (b < 1048576) return `${(b/1024).toFixed(1)} KB`
  if (b < 1073741824) return `${(b/1048576).toFixed(1)} MB`
  return `${(b/1073741824).toFixed(2)} GB`
}

function actionIcon(action: string) {
  if (action === 'copied') return <FileCheck size={12} style={{ color: 'var(--accent)', flexShrink: 0 }}/>
  if (action === 'removing') return <FileX size={12} style={{ color: 'var(--coral-light)', flexShrink: 0 }}/>
  return <FileCog size={12} style={{ color: 'var(--text3)', flexShrink: 0 }}/>
}

function actionLabel(action: string): string {
  const labels: Record<string, string> = {
    copied: 'Copied', skipped: 'Unchanged', removing: 'Removed',
  }
  return labels[action] ?? action
}

export function JobDetailView({ jobId, onNav }: Props) {
  const qc = useQueryClient()
  const toast = useToast()
  const [delModal, setDelModal] = useState(false)
  const [verifyModal, setVerifyModal] = useState(false)

  const { data: job } = useQuery({ queryKey: ['job', jobId], queryFn: () => getJob(jobId), refetchInterval: 5000 })
  // Mount names, so a source or destination on a mount shows which mount.
  const { data: mounts = [] } = useQuery({ queryKey: ['mounts'], queryFn: listMounts, staleTime: 60_000 })

  const { data: quarantine = [] } = useQuery({
    queryKey: ['quarantine', jobId],
    queryFn: () => listQuarantine(jobId),
    refetchInterval: 30000,
    staleTime: 10000,
  })

  const { data: allConflicts = [] } = useQuery({
    queryKey: ['conflicts', jobId],
    queryFn: () => listConflicts(jobId),
    refetchInterval: 10000,
    staleTime: 5000,
    enabled: job?.mode === 'two-way',
  })
  const pendingConflicts = allConflicts.filter(c => c.status === 'pending')

  const { data: versions = [] } = useQuery({
    queryKey: ['versions', jobId],
    queryFn: () => listVersionsByJob(jobId),
    refetchInterval: 30000,
    staleTime: 10000,
  })

  const restoreVer = useMutation({
    mutationFn: (id: number) => restoreVersion(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['versions', jobId] })
      toast('Version restored.', 'ok')
    },
    onError: (e: Error) => toast(e.message, 'err'),
  })


  // Global progress store — survives navigation
  const progress = useJobProgress(jobId)

  const run    = useMutation({ mutationFn: () => runJob(jobId),    onSuccess: () => { qc.invalidateQueries({queryKey:['job',jobId]}); toast('Job started.','ok') } })
  const verify = useMutation({
    mutationFn: () => verifyJob(jobId),
    onSuccess: () => { qc.invalidateQueries({queryKey:['job',jobId]}); toast('Verify started.','ok') },
    onError: (e) => toast(e instanceof ApiError ? `Could not start verify: ${e.message}` : 'Could not start verify.', 'err'),
  })
  const pause  = useMutation({ mutationFn: () => pauseJob(jobId),  onSuccess: () => { qc.invalidateQueries({queryKey:['job',jobId]}); toast('Job stopped.','info') } })
  const resume = useMutation({ mutationFn: () => resumeJob(jobId), onSuccess: () => { qc.invalidateQueries({queryKey:['job',jobId]}); toast('Job restarted.','ok') } })
  const del    = useMutation({ mutationFn: () => deleteJob(jobId), onSuccess: () => { qc.invalidateQueries({queryKey:['jobs']}); toast('Job deleted.','ok'); onNav('jobs') } })

  if (!job) return <div className="text3" style={{ padding: 24 }}>Loading…</div>

  const isRunning = job.status === 'running'

  // Bar % prefers bytes (bytesReviewed / bytesScanned) so the bar reflects real work
  // done on uneven file sizes. It falls back to the file count during the scanning
  // phase, or before any bytes have been observed.
  const pct = (() => {
    if (progress.bytesScanned > 0 && progress.bytesReviewed >= 0) {
      return Math.min(100, Math.round(progress.bytesReviewed / progress.bytesScanned * 100))
    }
    if (progress.filesTotal > 0) {
      return Math.round(progress.filesDone / progress.filesTotal * 100)
    }
    return 0
  })()

  const phaseLabel = (() => {
    switch (progress.phase) {
      case 'scanning':     return 'Scanning files…'
      case 'comparing':    return progress.kind === 'verify' ? 'Verifying both sides' : 'Comparing'
      case 'transferring': return 'Transferring'
      case 'verifying':    return 'Verifying'
      default:             return ''
    }
  })()

  // If the WS 'completed'/'error'/'paused' event was missed (connection timing, page refresh,
  // etc.), lastEvent stays at 'progress' or 'started' even after the job goes idle.
  // Fall back to job.status (polled every 5 s) as the authoritative terminal state.
  const terminalEvent: string = (() => {
    if (isRunning) return progress.lastEvent
    if (progress.lastEvent === 'completed' || progress.lastEvent === 'error' || progress.lastEvent === 'paused') return progress.lastEvent
    if (progress.lastEvent === '') return ''          // no WS data at all — keep panel hidden
    return job.status === 'error' ? 'error'
         : job.status === 'paused' ? 'paused'
         : 'completed'                               // idle/disabled → treat as completed
  })()

  return (
    <div>
      {/* Breadcrumb */}
      <div className="bc">
        <a onClick={() => onNav('jobs')}>Sync Jobs</a>
        <span className="bc-sep">/</span>
        <span>{job.name}</span>
      </div>

      {/* Header */}
      <div style={{ display: 'flex', alignItems: 'flex-start', gap: 16, marginBottom: 24 }}>
        <div style={{ flex: 1 }}>
          <div style={{ fontSize: 22, fontWeight: 700, marginBottom: 6 }}>{job.name}</div>
          <div className="flex gap12 fs12 text2" style={{ flexWrap: 'wrap' }}>
            <StatusBadge status={job.status} neverRun={job.last_run_at == null} />
            <ModePill mode={job.mode} />
            {job.watch_enabled && <span>FS watch</span>}
            {job.cron_schedule && <span>{job.cron_schedule}</span>}
            {job.bandwidth_limit_kb > 0 && <span>BW: {(job.bandwidth_limit_kb/1024).toFixed(1)} MB/s</span>}
          </div>
        </div>
        <div className="flex gap8">
          {job.status === 'running' && (
            <Button variant="secondary" onClick={() => pause.mutate()}><Square size={14}/> Stop</Button>
          )}
          {job.status === 'paused' && (
            <Button variant="secondary" onClick={() => resume.mutate()}><Play size={14}/> Restart</Button>
          )}
          {(job.status === 'idle' || job.status === 'error') && (
            <Button variant="secondary" onClick={() => run.mutate()}><Play size={14}/> Run now</Button>
          )}
          {(job.status === 'idle' || job.status === 'error') && job.mode !== 'two-way' && (
            <Button variant="secondary" onClick={() => setVerifyModal(true)}><ShieldCheck size={14}/> Verify</Button>
          )}
          <Button variant="secondary" onClick={() => onNav('edit-job', jobId)}><Pencil size={14}/> Edit</Button>
          <Button variant="ghost" onClick={() => setDelModal(true)}><Trash2 size={14}/></Button>
        </div>
      </div>

      {/* Live progress panel — shown while running, or while progress data exists from this session */}
      {(isRunning || terminalEvent !== '') && (
        <div className="run-panel" style={{ marginBottom: 20 }}>
          <div className="run-hd">
            <div className="flex gap8">
              {isRunning
                ? <Badge variant="running">{progress.kind === 'verify' ? 'Verifying' : 'Running'}</Badge>
                : <Badge variant={terminalEvent === 'completed' ? 'synced' : terminalEvent === 'paused' ? 'pending' : 'error'}>
                    {terminalEvent === 'completed' ? 'Completed' : terminalEvent === 'paused' ? 'Stopped' : 'Error'}
                  </Badge>
              }
            </div>
            {isRunning && (
              <Button variant="ghost" size="sm" onClick={() => pause.mutate()}>Stop</Button>
            )}
          </div>

          {/* Phase label sits directly above the bar so the user can name the activity
              they're watching. During scanning the percentage is meaningless — we'd
              be dividing by a growing denominator — so the bar is suppressed. */}
          {isRunning && phaseLabel && (
            <div style={{ fontSize: 12, color: 'var(--text3)', marginBottom: 6, fontWeight: 500 }}>
              {phaseLabel}
            </div>
          )}

          <ProgressBar pct={pct} height={8} />

          {/* Current file indicator — shows during scanning (evaluating), checking (reading to hash), copying (bytes moving),
              and removing (quarantine/delete). Only shown while the job is actively running. */}
          {isRunning && (progress.currentAction === 'scanning' || progress.currentAction === 'checking' || progress.currentAction === 'copying' || progress.currentAction === 'removing') && progress.currentFile && (
            <div style={{
              marginTop: 8,
              fontSize: 12,
              color: 'var(--text2)',
              display: 'flex',
              alignItems: 'center',
              gap: 6,
              overflow: 'hidden',
            }}>
              <span style={{ color: progress.currentAction === 'removing' ? 'var(--coral-light)' : 'var(--text3)', flexShrink: 0 }}>
                {progress.currentAction === 'copying' ? 'Copying:' : progress.currentAction === 'removing' ? 'Removing:' : progress.currentAction === 'checking' ? 'Checking:' : 'Scanning:'}
              </span>
              <span className="mono" style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                {progress.currentFile}
              </span>
            </div>
          )}

          {/* Stats row. Reviewed and Copied are reported separately so the user can
              tell at a glance "we looked at X, only Y bytes were actually written."
              During scanning, totals are not yet known so Reviewed shows the running
              discovery count and Copied stays at —. */}
          <div className="run-stats">
            <div>
              <div className="run-stat-label">Files Done</div>
              <div className="run-stat-val">
                {progress.filesDone} / {progress.filesTotal > 0 ? progress.filesTotal : (progress.filesScanned > 0 ? `${progress.filesScanned}…` : '?')}
              </div>
            </div>
            <div>
              <div className="run-stat-label">Reviewed</div>
              <div className="run-stat-val">
                {progress.bytesScanned > 0
                  ? `${fmtBytes(progress.bytesReviewed)} / ${fmtBytes(progress.bytesScanned)}`
                  : (progress.bytesReviewed > 0 ? fmtBytes(progress.bytesReviewed) : '—')}
              </div>
            </div>
            <div>
              <div className="run-stat-label">Copied</div>
              <div className="run-stat-val">
                {progress.bytesCopied > 0 ? fmtBytes(progress.bytesCopied) : '—'}
              </div>
            </div>
            <div>
              <div className="run-stat-label">Transfer Rate</div>
              <div className="run-stat-val">
                {progress.rateKBs > 0 ? `${(progress.rateKBs/1024).toFixed(1)} MB/s` : '—'}
              </div>
            </div>
            <div>
              <div className="run-stat-label">Remaining</div>
              <div className="run-stat-val">
                {!isRunning
                  ? '—'
                  : progress.etaSecs > 0
                    ? `~${Math.ceil(progress.etaSecs/60)} min`
                    : 'Calculating…'}
              </div>
            </div>
          </div>

          {/* Completion summary — "Reviewed X · Copied Y · N files unchanged" so the
              user understands what actually happened on a no-change or partial run. */}
          {!isRunning && terminalEvent === 'completed' && (progress.bytesReviewed > 0 || progress.filesSkipped > 0) && (
            <div style={{ marginTop: 10, fontSize: 12, color: 'var(--text2)' }}>
              Reviewed {fmtBytes(progress.bytesReviewed)} · Copied {fmtBytes(progress.bytesCopied)}
              {progress.filesSkipped > 0 ? ` · ${progress.filesSkipped} files unchanged` : ''}
            </div>
          )}

          {/* Recent file activity */}
          {progress.recentFiles.length > 0 && (
            <div style={{ marginTop: 12 }}>
              <div style={{ fontSize: 11, color: 'var(--text3)', fontWeight: 600, textTransform: 'uppercase', letterSpacing: '0.04em', marginBottom: 4 }}>
                Recent activity
              </div>
              <div style={{
                maxHeight: 160,
                overflowY: 'auto',
                border: '1px solid var(--border)',
                borderRadius: 'var(--radius)',
                background: 'var(--input-bg)',
              }}>
                {progress.recentFiles.map((f, i) => (
                  <div key={`${f.ts}-${f.relPath}`} style={{
                    display: 'flex',
                    alignItems: 'center',
                    gap: 8,
                    padding: '4px 10px',
                    borderBottom: i < progress.recentFiles.length - 1 ? '1px solid var(--border)' : undefined,
                    fontSize: 12,
                  }}>
                    {actionIcon(f.action)}
                    <span className="mono" style={{ flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', color: 'var(--text2)' }}>
                      {f.relPath}
                    </span>
                    <span style={{ color: 'var(--text3)', flexShrink: 0, fontSize: 11 }}>
                      {actionLabel(f.action)}
                    </span>
                  </div>
                ))}
              </div>
            </div>
          )}
        </div>
      )}

      <div className="grid2 sec-gap">
        {/* Configuration */}
        <Card>
          <CardHeader title="Configuration" action={<Button variant="ghost" size="sm" onClick={() => onNav('edit-job', jobId)}><Pencil size={12}/> Edit</Button>}/>
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10, fontSize: 13 }}>
            {[
              ['Source', <span className="mono fs12">{pathLabel(job.source_path, job.source_mount_id, mounts)}</span>],
              ['Destination', <span className="mono fs12">{pathLabel(job.destination_path, job.dest_mount_id, mounts)}</span>],
              ['Mode', <ModePill mode={job.mode} />],
              ['Trigger', job.watch_enabled && job.cron_schedule
                ? `FS watch & ${job.cron_schedule}`
                : job.watch_enabled ? 'FS watch' : job.cron_schedule || 'Manual'],
              ...(job.mode === 'two-way' ? [['Conflict strategy', job.conflict_strategy.replace(/-/g,' ')]] : []),
              ['Bandwidth limit', job.bandwidth_limit_kb > 0 ? `${(job.bandwidth_limit_kb/1024).toFixed(1)} MB/s` : 'None'],
              ['Hash algorithm', job.hash_algo === 'blake3' ? 'BLAKE3' : 'SHA-256'],
              ['Re-read source', job.full_checksum ? 'Every run (reads every source file)' : 'No (size and date check)'],
              ['Delta transfer', job.use_delta ? 'Enabled' : 'Disabled'],
            ].map(([label, val]) => (
              <div key={String(label)} className="flex gap8">
                <span className="text3 fw5" style={{ minWidth: 130 }}>{label}</span>
                <span>{val}</span>
              </div>
            ))}
            {job.last_error && (
              <div className="flex gap8">
                <span className="text3 fw5" style={{ minWidth: 130 }}>Last error</span>
                <span style={{ color: 'var(--coral-light)' }}>{job.last_error}</span>
              </div>
            )}
          </div>
        </Card>

        {/* Details */}
        <Card>
          <CardHeader title="Details"/>
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10, fontSize: 13 }}>
            {[
              ['Created',     fmtDate(job.created_at)],
              ['Last run',    fmtDate(job.last_run_at)],
              ['Status',      job.status],
            ].map(([label, val]) => (
              <div key={label} className="flex gap8">
                <span className="text3 fw5" style={{ minWidth: 130 }}>{label}</span>
                <span>{val}</span>
              </div>
            ))}
          </div>
        </Card>
      </div>

      {/* Pending conflicts — two-way jobs only, shown when conflicts exist */}
      {job.mode === 'two-way' && pendingConflicts.length > 0 && (
        <Card style={{ marginTop: 16 }}>
          <CardHeader title={`Pending Conflicts (${pendingConflicts.length})`} />
          <ConflictCard
            conflicts={pendingConflicts}
            onChanged={() => qc.invalidateQueries({ queryKey: ['conflicts', jobId] })}
          />
        </Card>
      )}

      {/* Quarantined files — shown below config/details when entries exist */}
      {quarantine.length > 0 && (
        <Card style={{ marginTop: 16 }}>
          <CardHeader title={`Quarantined Files (${quarantine.length})`} />
          <QuarantineCard
            entries={quarantine}
            onChanged={() => qc.invalidateQueries({ queryKey: ['quarantine', jobId] })}
          />
        </Card>
      )}

      {/* Version history — shown when any snapshots exist for this job */}
      {versions.length > 0 && (
        <Card style={{ marginTop: 16 }}>
          <CardHeader title={`Version History (${versions.length})`} />
          <div style={{ display: 'flex', flexDirection: 'column', gap: 0 }}>
            {versions.map((v, i) => (
              <div
                key={v.id}
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  gap: 10,
                  padding: '8px 0',
                  borderBottom: i < versions.length - 1 ? '1px solid var(--border)' : undefined,
                  fontSize: 13,
                }}
              >
                <History size={13} style={{ color: 'var(--text3)', flexShrink: 0 }} />
                <span className="mono fs12" style={{ flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', color: 'var(--text2)' }}>
                  {v.rel_path}
                </span>
                <span style={{ color: 'var(--text3)', flexShrink: 0, fontSize: 11 }}>
                  v{v.version_num}
                </span>
                <span style={{ color: 'var(--text3)', flexShrink: 0, fontSize: 11, minWidth: 52, textAlign: 'right' }}>
                  {fmtBytes(v.size_bytes)}
                </span>
                <span style={{ color: 'var(--text3)', flexShrink: 0, fontSize: 11, minWidth: 130 }}>
                  {new Date(v.created_at).toLocaleString()}
                </span>
                <Button
                  variant="ghost"
                  size="sm"
                  onClick={() => restoreVer.mutate(v.id)}
                >
                  Restore
                </Button>
              </div>
            ))}
          </div>
        </Card>
      )}

      <Modal
        open={verifyModal}
        title="Verify destination?"
        body={
          <div className="fs12 text2" style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            <span>
              Reads every source file and its copy on the destination and compares their content.
              Any destination copy that is missing or doesn&apos;t match is copied again from the source.
              Files that match have their hash recorded.
            </span>
            <span>
              Normal runs only compare sizes and dates, so this is the way to catch damage or edits
              that left those unchanged.
            </span>
            <span className="warn-text">
              ⚠ This reads all data on both sides{job.dest_mount_id != null || job.source_mount_id != null ? ', including over the network' : ''},
              which can take hours for large libraries. Stopping it part-way is safe; the next Verify starts again from the beginning.
            </span>
          </div>
        }
        confirmLabel="Start verify"
        onConfirm={() => { setVerifyModal(false); verify.mutate() }}
        onClose={() => setVerifyModal(false)}
      />

      <Modal
        open={delModal}
        title="Delete job?"
        body={`This will permanently delete "${job.name}". This cannot be undone.`}
        confirmLabel="Delete"
        confirmVariant="danger"
        onConfirm={() => del.mutate()}
        onClose={() => setDelModal(false)}
      />
    </div>
  )
}
