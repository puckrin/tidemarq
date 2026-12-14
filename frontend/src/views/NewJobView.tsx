import React, { useState, useEffect } from 'react'
import { Check, ArrowLeft, ArrowRight, ChevronDown } from 'lucide-react'
import { useMutation, useQueryClient, useQuery } from '@tanstack/react-query'
import { createJob, updateJob, getJob, listMounts, previewSchedule, ApiError } from '../api/client'
import { Button } from '../components/Button'
import { FilterEditor } from '../components/FilterEditor'
import { PathPicker } from '../components/PathPicker'
import { useToast } from '../components/Toast'
import type { Job, Mount, FilterRuleset } from '../api/types'
import type { View } from '../components/Sidebar'
import type { PathValue } from '../components/PathPicker'

interface Props {
  onNav: (v: View, id?: number) => void
  editJobId?: number   // set when editing an existing job
}

type Step = 1 | 2 | 3 | 4 | 5 | 6
const LAST_STEP: Step = 6

interface FormState {
  name: string
  source: PathValue
  dest: PathValue
  mode: Job['mode']
  conflict_strategy: Job['conflict_strategy']
  watch_enabled: boolean
  cron_schedule: string
  bandwidth_limit_kb: number
  full_checksum: boolean
  hash_algo: 'sha256' | 'blake3'
  use_delta: boolean
  filters: FilterRuleset
  quarantine_location: Job['quarantine_location']
}

const EMPTY_FILTERS: FilterRuleset = { exclude_hidden: false, rules: [] }

const INIT: FormState = {
  name: '',
  source: { path: '', mountId: null },
  dest:   { path: '', mountId: null },
  mode: 'one-way-backup',
  conflict_strategy: 'ask-user',
  watch_enabled: true,
  cron_schedule: '',
  bandwidth_limit_kb: 0,
  full_checksum: false,
  hash_algo: 'blake3',
  use_delta: false,
  filters: EMPTY_FILTERS,
  quarantine_location: 'destination',
}

function summariseFilters(rs: FilterRuleset): string {
  const parts: string[] = []
  if (rs.exclude_hidden) parts.push('exclude hidden')
  if (rs.rules.length > 0) parts.push(`${rs.rules.length} rule${rs.rules.length === 1 ? '' : 's'}`)
  return parts.length === 0 ? 'None' : parts.join(' · ')
}

function jobToForm(j: Job): FormState {
  return {
    name:               j.name,
    source:             { path: j.source_path,      mountId: j.source_mount_id ?? null },
    dest:               { path: j.destination_path, mountId: j.dest_mount_id   ?? null },
    mode:               j.mode,
    conflict_strategy:  j.conflict_strategy,
    watch_enabled:      j.watch_enabled,
    cron_schedule:      j.cron_schedule ?? '',
    bandwidth_limit_kb: j.bandwidth_limit_kb,
    full_checksum:      j.full_checksum,
    hash_algo:          (j.hash_algo ?? 'blake3') as 'sha256' | 'blake3',
    use_delta:          j.use_delta ?? false,
    // The API omits `rules` when there are none (Go omitempty), e.g. a job
    // with only "exclude hidden" set. Default it so the editor can render.
    filters:            j.filters
                          ? { exclude_hidden: j.filters.exclude_hidden ?? false, rules: j.filters.rules ?? [] }
                          : EMPTY_FILTERS,
    quarantine_location: j.quarantine_location ?? 'destination',
  }
}

function pathLabel(pv: PathValue, mounts: Mount[]): string {
  if (pv.mountId != null) {
    const mount = mounts.find(m => m.id === pv.mountId)
    const label = mount ? mount.name : `Mount ${pv.mountId}`
    return `[${label}]${pv.path ? ` ${pv.path}` : ' /'}`
  }
  return pv.path || '—'
}

const MODE_OPTIONS: { value: Job['mode']; title: string; desc: string }[] = [
  { value: 'one-way-backup', title: 'One-way backup',  desc: 'Source changes copy to destination. Deletions on source are not replicated — files remain on destination.' },
  { value: 'one-way-mirror', title: 'One-way mirror',  desc: 'Destination becomes an exact mirror of source. Deletions on source are replicated to destination.' },
  { value: 'two-way',        title: 'Two-way',         desc: 'Changes on either side propagate to the other. Conflicts are detected and queued for resolution.' },
]

const STRATEGY_OPTIONS: { value: Job['conflict_strategy']; label: string }[] = [
  { value: 'newest-wins',      label: 'Newest wins — keep the more recently modified file' },
  { value: 'largest-wins',     label: 'Largest wins — keep the larger file' },
  { value: 'source-wins',      label: 'Source wins — source always takes precedence' },
  { value: 'destination-wins', label: 'Destination wins — destination always takes precedence' },
  { value: 'ask-user',         label: 'Ask user — queue conflict for manual resolution' },
]

// "invalid cron schedule: the hour field …" → "The hour field …"
function scheduleErrorText(msg: string): string {
  const detail = msg.replace(/^invalid cron schedule:\s*/i, '')
  return detail.charAt(0).toUpperCase() + detail.slice(1)
}

// e.g. "Tue 15 Dec, 02:00" in the browser's timezone.
function formatRunTime(iso: string): string {
  return new Date(iso).toLocaleString(undefined, {
    weekday: 'short', day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit',
  })
}

function StepIndicator({ step, current }: { step: number; current: Step }) {
  const done   = step < current
  const active = step === current
  const labels = ['Source & Name', 'Destination', 'Mode', 'Filters', 'Schedule & Transfer', 'Review']
  return (
    <div className={`step${active ? ' active' : done ? ' done' : ''}`}>
      <div className="step-num">{done ? <Check size={12}/> : step}</div>
      <span className="step-lbl">{labels[step - 1]}</span>
    </div>
  )
}

export function NewJobView({ onNav, editJobId }: Props) {
  const qc    = useQueryClient()
  const toast = useToast()
  const isEdit = editJobId != null

  const [step, setStep]         = useState<Step>(1)
  const [form, setForm]         = useState<FormState>(INIT)
  const [ready, setReady]       = useState(!isEdit)   // false until existing job loaded
  const [showAdvanced, setShowAdvanced] = useState(false)

  // Mounts list for name lookup in labels
  const { data: mounts = [] } = useQuery({
    queryKey: ['mounts'],
    queryFn:  listMounts,
    staleTime: 60_000,
  })

  // Load existing job when editing
  const { data: existingJob } = useQuery({
    queryKey: ['job', editJobId],
    queryFn:  () => getJob(editJobId!),
    enabled:  isEdit,
    staleTime: Infinity,
  })

  useEffect(() => {
    if (existingJob && !ready) {
      setForm(jobToForm(existingJob))
      setReady(true)
    }
  }, [existingJob, ready])

  const set = (updates: Partial<FormState>) => setForm(f => ({ ...f, ...updates }))

  // Check the cron schedule with the server as it is typed (debounced), so a
  // malformed one is caught on this step rather than at Create.
  const cronTrimmed = form.cron_schedule.trim()
  const [cronChecked, setCronChecked] = useState(cronTrimmed)
  useEffect(() => {
    const t = setTimeout(() => setCronChecked(cronTrimmed), 400)
    return () => clearTimeout(t)
  }, [cronTrimmed])
  const schedule = useQuery({
    queryKey:  ['schedule-preview', cronChecked],
    queryFn:   () => previewSchedule(cronChecked),
    enabled:   step === 5 || step === LAST_STEP,
    retry:     false,
    staleTime: 30_000,
  })
  const cronSettled = cronChecked === cronTrimmed && !schedule.isFetching
  const cronError = cronSettled && schedule.error instanceof ApiError && schedule.error.code === 'invalid_schedule'
    ? scheduleErrorText(schedule.error.message)
    : null

  const save = useMutation({
    mutationFn: () => {
      const watchDisabled = form.mode === 'two-way' &&
        (form.source.mountId != null || form.dest.mountId != null)
      // Omit `filters` when empty so the API treats it as no-filtering (its
      // own collapse-to-nil rule). Sending an explicit empty ruleset would
      // work too — the backend handles both — but omitting keeps the wire
      // payload tidy and matches the Update-clears-by-omission semantics.
      const filtersPayload = form.filters.rules.length === 0 && !form.filters.exclude_hidden
        ? undefined
        : form.filters
      const payload = {
        name:               form.name,
        source_path:        form.source.path,
        destination_path:   form.dest.path,
        source_mount_id:    form.source.mountId ?? undefined,
        dest_mount_id:      form.dest.mountId ?? undefined,
        mode:               form.mode,
        conflict_strategy:  form.conflict_strategy,
        watch_enabled:      watchDisabled ? false : form.watch_enabled,
        cron_schedule:      cronTrimmed,
        bandwidth_limit_kb: form.bandwidth_limit_kb,
        full_checksum:      form.full_checksum,
        hash_algo:          form.hash_algo,
        use_delta:          form.use_delta,
        filters:            filtersPayload,
        quarantine_location: form.quarantine_location,
      }
      return isEdit ? updateJob(editJobId!, payload) : createJob(payload)
    },
    onSuccess: (job) => {
      qc.invalidateQueries({ queryKey: ['jobs'] })
      qc.invalidateQueries({ queryKey: ['job', job.id] })
      toast(isEdit ? `Job "${job.name}" updated.` : `Job "${job.name}" created.`, 'ok')
      onNav('job-detail', job.id)
    },
    onError: (err) => {
      const base = isEdit ? 'Failed to update job.' : 'Failed to create job.'
      toast(err instanceof ApiError ? `${base} ${err.message}` : base, 'err')
    },
  })

  // The server's validation message (e.g. "invalid cron_schedule: …"), when it sent one.
  const saveErrorDetail = save.error instanceof ApiError ? save.error.message : null

  if (isEdit && !ready) {
    return <div className="text3" style={{ padding: 24 }}>Loading…</div>
  }

  const stepRow = (
    <div className="steps">
      {[1, 2, 3, 4, 5, 6].map((s, i) => (
        <React.Fragment key={s}>
          <StepIndicator step={s} current={step} />
          {i < 5 && <div className={`step-line${s < step ? ' done' : ''}`} />}
        </React.Fragment>
      ))}
    </div>
  )

  const navRow = (
    <div className="flex gap8" style={{ justifyContent: 'flex-end', marginTop: 16 }}>
      <Button variant="ghost" onClick={() => isEdit ? onNav('job-detail', editJobId) : onNav('jobs')}>
        Cancel
      </Button>
      {step > 1 && (
        <Button variant="secondary" onClick={() => setStep(s => (s - 1) as Step)}>
          <ArrowLeft size={14}/> Back
        </Button>
      )}
      {step < LAST_STEP
        ? <Button
            variant="primary"
            onClick={() => setStep(s => (s + 1) as Step)}
            disabled={step === 5 && cronError != null}
          >
            Next <ArrowRight size={14}/>
          </Button>
        : <Button variant="primary" onClick={() => save.mutate()} disabled={save.isPending}>
            {save.isPending
              ? (isEdit ? 'Saving…' : 'Creating…')
              : <><Check size={14}/> {isEdit ? 'Save changes' : 'Create job'}</>}
          </Button>
      }
    </div>
  )

  return (
    <div>
      <div className="bc">
        <a onClick={() => onNav('jobs')}>Sync Jobs</a>
        <span className="bc-sep">/</span>
        {isEdit && (
          <>
            <a onClick={() => onNav('job-detail', editJobId)}>{form.name || 'Job'}</a>
            <span className="bc-sep">/</span>
          </>
        )}
        <span>{isEdit ? 'Edit' : 'New Job'}</span>
      </div>
      <div className="page-title mb24">{isEdit ? 'Edit Sync Job' : 'Create Sync Job'}</div>

      {stepRow}

      <div style={{ maxWidth: 720 }}>

        {/* Step 1 — Name + Source */}
        {step === 1 && (
          <div className="card mb16">
            <div className="card-title mb16">Step 1 — Name &amp; Source</div>
            <div className="fg">
              <label htmlFor="nj-name" className="fl">Job name</label>
              <input
                id="nj-name"
                className="fi"
                placeholder="e.g. Documents → NAS Backup"
                value={form.name}
                onChange={e => set({ name: e.target.value })}
              />
            </div>
            <div className="fg" style={{ marginBottom: 0 }}>
              <PathPicker
                label="Source"
                value={form.source}
                onChange={source => set({ source })}
              />
              <div className="fhint">
                Select a local folder or a configured network mount, then browse to the directory.
              </div>
            </div>
          </div>
        )}

        {/* Step 2 — Destination */}
        {step === 2 && (
          <>
            {(form.source.path || form.source.mountId != null) && (
              <div className="card mb16">
                <div className="card-title mb16">
                  Step 1 — Source{' '}
                  <span className="badge b-synced" style={{ marginLeft: 8 }}>
                    <Check size={10}/> Selected
                  </span>
                </div>
                <div className="mono fs12 text2" style={{ padding: '10px 12px', background: 'var(--input-bg)', borderRadius: 'var(--radius)', border: '1px solid var(--input-border)' }}>
                  {pathLabel(form.source, mounts)}
                </div>
              </div>
            )}
            <div className="card mb16">
              <div className="card-title mb16">Step 2 — Destination</div>
              <div className="fg" style={{ marginBottom: 0 }}>
                <PathPicker
                  label="Destination"
                  value={form.dest}
                  onChange={dest => set({ dest })}
                />
                <div className="fhint">
                  Select where synced files will be written.
                </div>
              </div>
            </div>
          </>
        )}

        {/* Step 3 — Mode */}
        {step === 3 && (
          <div className="card mb16">
            <div className="card-title mb16">Step 3 — Sync Mode</div>
            <div className="mode-cards">
              {MODE_OPTIONS.map(m => (
                <div
                  key={m.value}
                  className={`mode-card${form.mode === m.value ? ' sel' : ''}`}
                  onClick={() => set({ mode: m.value, ...(m.value !== 'two-way' ? { conflict_strategy: 'ask-user' } : {}) })}
                >
                  <div className="mc-title">{m.title}</div>
                  <div className="mc-desc">{m.desc}</div>
                </div>
              ))}
            </div>
            <div className="fg" style={{ marginBottom: 0, marginTop: 8, opacity: form.mode !== 'two-way' ? 0.45 : 1 }}>
              <label className="fl">Conflict strategy</label>
              <select
                className="fs"
                value={form.conflict_strategy}
                disabled={form.mode !== 'two-way'}
                onChange={e => set({ conflict_strategy: e.target.value as Job['conflict_strategy'] })}
              >
                {STRATEGY_OPTIONS.map(o => (
                  <option key={o.value} value={o.value}>{o.label}</option>
                ))}
              </select>
              <div className="fhint">
                {form.mode !== 'two-way'
                  ? 'Only applicable to two-way sync.'
                  : 'How to handle files modified on both sides simultaneously.'}
              </div>
            </div>
            {form.mode === 'one-way-mirror' && form.dest.mountId != null && (
              <div className="fg" style={{ marginBottom: 0, marginTop: 16 }}>
                <label className="fl">Quarantine location</label>
                <select
                  className="fs"
                  value={form.quarantine_location}
                  onChange={e => set({ quarantine_location: e.target.value as Job['quarantine_location'] })}
                >
                  <option value="destination">On the destination share</option>
                  <option value="local">On the tidemarq server</option>
                </select>
                {form.quarantine_location === 'destination' ? (
                  <div className="fhint">
                    Recommended. When a file is deleted from the source, its copy on the share is moved into a hidden
                    {' '}<span className="mono">.tidemarq-quarantine</span> folder on the same share. This is instant,
                    whatever the file size. Quarantined files keep using space on the share until the soft delete
                    retention period ends.
                  </div>
                ) : (
                  <>
                    <div className="fhint">
                      When a file is deleted from the source, tidemarq downloads its copy from the share to this server,
                      checks it, and only then removes it from the share. Restoring uploads it back. The share never
                      holds quarantined files.
                    </div>
                    <div className="warn-box" role="note" data-testid="local-quarantine-warning">
                      <strong>⚠ Use with care</strong>
                      <ul>
                        <li>
                          <strong>Every deletion is a full download.</strong> Removing a large folder on the source means
                          transferring all of it from the share before the run can finish.
                        </li>
                        <li>
                          <strong>It uses this server's disk.</strong> Quarantined files sit in tidemarq's data folder
                          until the soft delete retention period ends (Settings). If that disk fills up, every job and
                          tidemarq's own database are affected, not just this one.
                        </li>
                        <li>
                          <strong>Restores are uploads.</strong> Getting a file back copies it over the network again.
                        </li>
                        <li>
                          <strong>Outside the share's own protection.</strong> Snapshots or backups of the share will not
                          include files quarantined here.
                        </li>
                      </ul>
                      <div style={{ marginTop: 6 }}>
                        Choose this only if the share has no space to spare or other people or apps must not see a
                        quarantine folder. Otherwise keep quarantine on the share.
                      </div>
                    </div>
                  </>
                )}
              </div>
            )}
          </div>
        )}

        {/* Step 4 — Filters */}
        {step === 4 && (
          <div className="card mb16">
            <div className="card-title mb16">Step 4 — File Filters</div>
            <div className="text3 mb16" style={{ fontSize: 13 }}>
              Optional rules to exclude (or force-include) files from this job. Leave empty to sync every file the source contains.
            </div>
            <FilterEditor
              value={form.filters}
              onChange={filters => set({ filters })}
            />
          </div>
        )}

        {/* Step 5 — Schedule & Transfer */}
        {step === 5 && (
          <div className="card mb16">
            <div className="card-title mb16">Step 5 — Schedule &amp; Transfer</div>
            <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
              {(() => {
                const watchDisabled = form.mode === 'two-way' &&
                  (form.source.mountId != null || form.dest.mountId != null)
                return (
                  <div className="flex gap12" style={{ alignItems: 'flex-start', opacity: watchDisabled ? 0.5 : 1 }}>
                    <label className="toggle" style={{ marginTop: 3 }}>
                      <input
                        type="checkbox"
                        checked={!watchDisabled && form.watch_enabled}
                        disabled={watchDisabled}
                        onChange={e => !watchDisabled && set({ watch_enabled: e.target.checked })}
                      />
                      <span className="tog-sl"/>
                    </label>
                    <div>
                      <div style={{ fontSize: 13, fontWeight: 500 }}>Filesystem watch</div>
                      <div className="fs12 text2">
                        {watchDisabled
                          ? 'Not available for two-way sync with network mounts — filesystem events cannot be received from remote paths. Use a cron schedule instead.'
                          : 'Trigger sync immediately when files change on the source'}
                      </div>
                    </div>
                  </div>
                )
              })()}
              <div className="fg" style={{ marginBottom: 0 }}>
                <label htmlFor="nj-cron" className="fl">Cron schedule (optional)</label>
                <input
                  id="nj-cron"
                  className="fi mono"
                  style={{ maxWidth: 200, fontSize: 13 }}
                  placeholder="0 2 * * *"
                  value={form.cron_schedule}
                  onChange={e => set({ cron_schedule: e.target.value })}
                  aria-invalid={cronError != null}
                  aria-describedby="nj-cron-status"
                />
                <div id="nj-cron-status" className="fhint" aria-live="polite">
                  {cronError != null
                    ? <span style={{ color: 'var(--coral-light)' }}>{cronError}</span>
                    : cronSettled && cronTrimmed !== '' && schedule.data?.next_runs.length
                      ? <>Next runs (your time): {schedule.data.next_runs.map(formatRunTime).join(' · ')}</>
                      : null}
                </div>
                <div className="fhint">
                  Leave blank to disable scheduled runs. Five fields: minute, hour, day of month, month, day of week.
                  Example: <code>0 2 * * *</code> = daily at 02:00.
                  {schedule.data?.timezone && <> Runs on the server's clock ({schedule.data.timezone}).</>}
                </div>
              </div>
              <div className="fg" style={{ marginBottom: 0 }}>
                <label className="fl">Bandwidth limit (KB/s, 0 = unlimited)</label>
                <input
                  className="fi"
                  style={{ maxWidth: 150 }}
                  type="number"
                  min={0}
                  value={form.bandwidth_limit_kb}
                  onChange={e => set({ bandwidth_limit_kb: Number(e.target.value) })}
                />
              </div>
              {/* Advanced settings */}
              <div
                onClick={() => setShowAdvanced(v => !v)}
                style={{ display: 'flex', alignItems: 'center', gap: 6, cursor: 'pointer', userSelect: 'none', fontSize: 13, color: 'var(--text2)', paddingTop: 4 }}
              >
                <ChevronDown size={14} style={{ transform: showAdvanced ? 'rotate(0deg)' : 'rotate(-90deg)', transition: 'transform 0.15s', flexShrink: 0 }} />
                <span>Advanced settings</span>
              </div>
              {showAdvanced && (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 16, borderLeft: '2px solid var(--border)', paddingLeft: 16 }}>
                  <div className="fg" style={{ marginBottom: 0 }}>
                    <label className="fl">Hash algorithm</label>
                    <select
                      className="fs"
                      style={{ maxWidth: 260 }}
                      value={form.hash_algo}
                      onChange={e => set({ hash_algo: e.target.value as 'sha256' | 'blake3' })}
                    >
                      <option value="blake3">BLAKE3 (recommended)</option>
                      <option value="sha256">SHA-256</option>
                    </select>
                    <div className="fhint">
                      Algorithm used to verify file integrity after each transfer and detect changes between runs.
                      BLAKE3 is significantly faster than SHA-256 with equivalent security.
                    </div>
                  </div>
                  <div className="flex gap12" style={{ alignItems: 'flex-start' }}>
                    <label className="toggle" style={{ marginTop: 3 }}>
                      <input
                        type="checkbox"
                        checked={form.full_checksum}
                        onChange={e => set({ full_checksum: e.target.checked })}
                      />
                      <span className="tog-sl"/>
                    </label>
                    <div>
                      <div style={{ fontSize: 13, fontWeight: 500 }}>Re-read source files on every run</div>
                      <div className="fs12 text2" style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
                        <span>
                          By default, runs are fast: a file is treated as unchanged when its size and modification
                          time match the last sync, and is skipped without being read. On a job's first run, files
                          the destination already has with the same size and modification time are recorded
                          instead of copied.
                        </span>
                        <span>
                          Turn this on if the source has unreliable timestamps (some SMB shares, FAT32 volumes),
                          so that changes which keep the same size and date are still caught. Every source file
                          is then read and hashed on every run, and on the first run existing destination files
                          are also read to confirm they match.
                        </span>
                        <span>
                          This re-reads the <strong>source</strong> only. Destination files that change size or
                          date are re-copied on every run either way; to check destination content, use
                          {' '}<strong>Verify</strong> on the job&apos;s page.
                        </span>
                        <span className="warn-text">
                          ⚠ Every run reads the entire source, which can take hours for large libraries.
                        </span>
                      </div>
                    </div>
                  </div>
                  <div className="flex gap12" style={{ alignItems: 'flex-start' }}>
                    <label className="toggle" style={{ marginTop: 3 }}>
                      <input
                        type="checkbox"
                        checked={form.use_delta}
                        onChange={e => set({ use_delta: e.target.checked })}
                      />
                      <span className="tog-sl"/>
                    </label>
                    <div>
                      <div style={{ fontSize: 13, fontWeight: 500 }}>Delta transfer</div>
                      <div className="fs12 text2">
                        For large files with small changes, only the modified regions are transferred.
                        Uses a rolling checksum (Adler-32) to identify unchanged blocks.
                        Applied to local-to-local transfers only. Files smaller than 64 KB are always copied in full.
                      </div>
                    </div>
                  </div>
                </div>
              )}
            </div>
          </div>
        )}

        {/* Step 6 — Review */}
        {step === 6 && (
          <div className="card mb16">
            <div className="card-title mb16">Step 6 — Review</div>
            {save.isError && (
              <div style={{ color: 'var(--coral-light)', marginBottom: 16, fontSize: 13 }}>
                {isEdit ? 'Failed to save changes.' : 'Failed to create job.'}{' '}
                {saveErrorDetail ?? 'Please check your settings and try again.'}
              </div>
            )}
            <div style={{ display: 'flex', flexDirection: 'column', gap: 12, fontSize: 13 }}>
              {(() => {
                const watchDisabled = form.mode === 'two-way' &&
                  (form.source.mountId != null || form.dest.mountId != null)
                const effectiveWatch = !watchDisabled && form.watch_enabled
                return ([
                ['Name',             form.name || '—'],
                ['Source',           <span className="mono fs12">{pathLabel(form.source, mounts)}</span>],
                ['Destination',      <span className="mono fs12">{pathLabel(form.dest, mounts)}</span>],
                ['Mode',             form.mode.replace(/-/g, ' ')],
                ...(form.mode === 'two-way' ? [['Conflict strategy', form.conflict_strategy.replace(/-/g, ' ')] as [string, React.ReactNode]] : []),
                ...(form.mode === 'one-way-mirror' && form.dest.mountId != null
                  ? [['Quarantine', form.quarantine_location === 'destination' ? 'On the destination share' : 'On the tidemarq server'] as [string, React.ReactNode]]
                  : []),
                ['FS watch',         effectiveWatch ? 'Enabled' : watchDisabled ? 'Disabled (network mount)' : 'Disabled'],
                ['Cron schedule',    cronTrimmed
                  ? <>{cronTrimmed}{cronSettled && schedule.data?.next_runs[0] && <span className="text3"> — next run {formatRunTime(schedule.data.next_runs[0])}</span>}</>
                  : 'None'],
                ['Bandwidth limit',  form.bandwidth_limit_kb > 0 ? `${form.bandwidth_limit_kb} KB/s` : 'Unlimited'],
                ['Filters',          summariseFilters(form.filters)],
                ['Hash algorithm',   form.hash_algo === 'blake3' ? 'BLAKE3' : 'SHA-256'],
                ['Re-read source', form.full_checksum ? 'Every run (slower, reads every source file)' : 'No (size and date check)'],
                ['Delta transfer',   form.use_delta ? 'Enabled' : 'Disabled'],
              ] as [string, React.ReactNode][]).map(([label, val]) => (
                <div key={label} className="flex gap8">
                  <span className="text3 fw5" style={{ minWidth: 160 }}>{label}</span>
                  <span>{val}</span>
                </div>
              ))
              })()}
            </div>
          </div>
        )}

        {navRow}
      </div>
    </div>
  )
}
