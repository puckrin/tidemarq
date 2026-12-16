import { useState } from 'react'
import { ScrollText, Download } from 'lucide-react'
import { useQuery } from '@tanstack/react-query'
import { listJobs, listAuditLog, exportAuditLog } from '../api/client'
import { Button } from '../components/Button'
import { Card } from '../components/Card'
import type { View } from '../components/Sidebar'
import type { AuditEntry } from '../api/types'

interface Props { onNav: (v: View, id?: number) => void }

function fmtTime(d: Date) {
  return d.toLocaleString(undefined, {
    year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit', second: '2-digit',
  })
}

type EntryType = 'sync' | 'error' | 'system'

const ERROR_EVENTS = new Set(['job_failed', 'verify_mismatch', 'login_failed', 'login_rate_limited'])
const SYSTEM_EVENTS = new Set(['login_success', 'password_changed', 'user_created', 'user_updated', 'user_deleted'])

function eventType(e: Pick<AuditEntry, 'event' | 'job_id'>): EntryType {
  if (ERROR_EVENTS.has(e.event)) return 'error'
  if (SYSTEM_EVENTS.has(e.event)) return 'system'
  return e.job_id != null ? 'sync' : 'system'
}

function typeCls(t: EntryType) {
  if (t === 'error')  return 'lt-error'
  if (t === 'system') return 'lt-system'
  return 'lt-sync'
}

function typeLabel(t: EntryType) {
  return t
}

interface DisplayEntry {
  id: string
  ts: Date
  jobId?: number
  jobName: string
  type: EntryType
  message: string
  detail?: string
}

function dbToDisplay(e: AuditEntry): DisplayEntry {
  return {
    id:      `db-${e.id}`,
    ts:      new Date(e.created_at),
    jobId:   e.job_id,
    jobName: e.job_id != null ? (e.job_name || `Job #${e.job_id}`) : (e.actor || 'System'),
    type:    eventType(e),
    message: e.message,
    detail:  e.detail || undefined,
  }
}

export function AuditView({ onNav }: Props) {
  const [filterJobId, setFilterJobId] = useState<number | undefined>()
  const [filterType,  setFilterType]  = useState<'all' | EntryType>('all')

  const { data: jobs = [] } = useQuery({ queryKey: ['jobs'], queryFn: listJobs })

  const { data: dbEntries = [] } = useQuery({
    queryKey: ['audit-log', filterJobId],
    queryFn: () => listAuditLog({ job_id: filterJobId, limit: 500 }),
    refetchInterval: 5000,
    staleTime: 2000,
  })

  const allEntries: DisplayEntry[] = dbEntries
    .filter(e => filterType === 'all' || eventType(e) === filterType)
    .map(dbToDisplay)
    .sort((a, b) => b.ts.getTime() - a.ts.getTime())
    .slice(0, 500)

  const handleExport = (fmt: 'csv' | 'json') => {
    exportAuditLog(fmt, filterJobId).catch(() => { /* error surfaced by auth:expired event if 401 */ })
  }

  return (
    <div>
      <div className="page-hd">
        <div className="page-title">Audit Log</div>
        <div className="mla flex gap8">
          <Button variant="ghost" size="sm" onClick={() => handleExport('csv')}>
            <Download size={13}/> CSV
          </Button>
          <Button variant="ghost" size="sm" onClick={() => handleExport('json')}>
            <Download size={13}/> JSON
          </Button>
        </div>
      </div>

      {/* Filters */}
      <div className="flex gap8 mb16" style={{ flexWrap: 'wrap' }}>
        <select
          className="fs"
          style={{ width: 200, fontSize: 13 }}
          value={filterJobId ?? ''}
          onChange={e => setFilterJobId(e.target.value ? Number(e.target.value) : undefined)}
        >
          <option value="">All jobs</option>
          {jobs.map(j => <option key={j.id} value={j.id}>{j.name}</option>)}
        </select>

        <div className="pills" style={{ marginBottom: 0 }}>
          {(['all', 'sync', 'error', 'system'] as const).map(f => (
            <button
              key={f}
              className={`pill${filterType === f ? ' on' : ''}`}
              onClick={() => setFilterType(f)}
            >
              {f.charAt(0).toUpperCase() + f.slice(1)}
            </button>
          ))}
        </div>
      </div>

      <Card>
        {allEntries.length === 0 && (
          <div className="empty">
            <ScrollText size={44}/>
            <div className="empty-title">No log entries</div>
            <div className="empty-desc">
              Entries appear here as jobs run. Run a sync job to see events.
            </div>
            <Button variant="primary" onClick={() => onNav('jobs')}>Go to Sync Jobs</Button>
          </div>
        )}

        {allEntries.map(e => (
          <div key={e.id} className="log-entry">
            <div className="log-time">{fmtTime(e.ts)}</div>
            <div className="log-body">
              <span className={`log-type ${typeCls(e.type)}`}>{typeLabel(e.type)}</span>
              <div
                className="log-msg"
                style={{ cursor: e.jobId ? 'pointer' : 'default' }}
                onClick={() => e.jobId && onNav('job-detail', e.jobId)}
              >
                {e.jobName} — {e.message}
              </div>
              {e.detail && <div className="log-detail">{e.detail}</div>}
            </div>
          </div>
        ))}

        {allEntries.length > 0 && (
          <div className="text3 fs12" style={{ paddingTop: 12, textAlign: 'center' }}>
            {allEntries.length} entr{allEntries.length === 1 ? 'y' : 'ies'}
          </div>
        )}
      </Card>
    </div>
  )
}
