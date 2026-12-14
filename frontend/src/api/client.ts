import type { Job, SchedulePreview, Conflict, FileVersion, QuarantineEntry, User, HealthResponse, Mount, MountInput, AuditEntry, BrowseResponse, AppSettings } from './types'

const BASE = '/api/v1'

export class ApiError extends Error {
  constructor(public code: string, message: string) {
    super(message)
    this.name = 'ApiError'
  }
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const token = localStorage.getItem('token')
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
    ...(init.headers as Record<string, string>),
  }
  if (token) headers['Authorization'] = `Bearer ${token}`

  const res = await fetch(path, { ...init, headers })

  if (res.status === 401) {
    localStorage.removeItem('token')
    window.dispatchEvent(new Event('auth:expired'))
    throw new ApiError('unauthorized', 'Session expired')
  }

  if (!res.ok) {
    let code = 'unknown'
    let message = res.statusText
    try {
      const body = await res.json() as { code?: string; error?: string }
      code = body.code ?? code
      message = body.error ?? message
    } catch { /* ignore */ }
    throw new ApiError(code, message)
  }

  // 204, and 202 from run/verify/pause/resume, carry no body; parsing it as
  // JSON would throw and make a successful call look like a failure.
  const text = await res.text()
  return (text ? JSON.parse(text) : undefined) as T
}

// Auth
export const login = (username: string, password: string) =>
  request<{ token: string }>(`${BASE}/auth/login`, {
    method: 'POST',
    body: JSON.stringify({ username, password }),
  })

export const getWsToken = () =>
  request<{ token: string }>(`${BASE}/auth/ws-token`)

// Rotate the authenticated user's password. Returns a fresh JWT without the
// password_change_required flag. Used both for the initial forced-change flow
// and for any voluntary password rotation.
export const changePassword = (currentPassword: string, newPassword: string) =>
  request<{ token: string }>(`${BASE}/auth/change-password`, {
    method: 'POST',
    body: JSON.stringify({ current_password: currentPassword, new_password: newPassword }),
  })

// Health
export const getHealth = () => request<HealthResponse>('/health')

// Jobs
export const listJobs = () => request<Job[]>(`${BASE}/jobs`)
export const getJob = (id: number) => request<Job>(`${BASE}/jobs/${id}`)
export const createJob = (data: Partial<Job>) =>
  request<Job>(`${BASE}/jobs`, { method: 'POST', body: JSON.stringify(data) })
export const updateJob = (id: number, data: Partial<Job>) =>
  request<Job>(`${BASE}/jobs/${id}`, { method: 'PUT', body: JSON.stringify(data) })
// Validates a cron schedule and returns its next run times, as the server
// will run it. Rejects with ApiError code 'invalid_schedule' when malformed.
export const previewSchedule = (schedule: string) =>
  request<SchedulePreview>(`${BASE}/jobs/schedule-preview?schedule=${encodeURIComponent(schedule)}`)
export const deleteJob = (id: number) =>
  request<void>(`${BASE}/jobs/${id}`, { method: 'DELETE' })
export const runJob = (id: number) =>
  request<void>(`${BASE}/jobs/${id}/run`, { method: 'POST' })
export const verifyJob = (id: number) =>
  request<void>(`${BASE}/jobs/${id}/verify`, { method: 'POST' })
export const pauseJob = (id: number) =>
  request<void>(`${BASE}/jobs/${id}/pause`, { method: 'POST' })
export const resumeJob = (id: number) =>
  request<void>(`${BASE}/jobs/${id}/resume`, { method: 'POST' })

// Conflicts
export const listConflicts = (jobId?: number) =>
  request<Conflict[]>(`${BASE}/conflicts${jobId ? `?job_id=${jobId}` : ''}`)
export const resolveConflict = (id: number, action: string) =>
  request<void>(`${BASE}/conflicts/${id}/resolve`, {
    method: 'POST',
    body: JSON.stringify({ action }),
  })
export const clearResolvedConflicts = (jobId?: number) =>
  request<void>(`${BASE}/conflicts/clear-resolved${jobId != null ? `?job_id=${jobId}` : ''}`, { method: 'POST' })

// Versions
export const listVersions = (jobId: number, path: string) =>
  request<FileVersion[]>(`${BASE}/versions?job_id=${jobId}&path=${encodeURIComponent(path)}`)
export const listVersionsByJob = (jobId: number) =>
  request<FileVersion[]>(`${BASE}/versions?job_id=${jobId}`)
export const restoreVersion = (id: number) =>
  request<void>(`${BASE}/versions/${id}/restore`, { method: 'POST' })

// Quarantine
export const listQuarantine = (jobId?: number) =>
  request<QuarantineEntry[]>(`${BASE}/quarantine${jobId ? `?job_id=${jobId}` : ''}`)
export const listRemovedQuarantine = (jobId?: number) =>
  request<QuarantineEntry[]>(`${BASE}/quarantine/removed${jobId != null ? `?job_id=${jobId}` : ''}`)
export const restoreQuarantine = (id: number) =>
  request<void>(`${BASE}/quarantine/${id}/restore`, { method: 'POST' })
export const deleteQuarantineEntry = (id: number) =>
  request<void>(`${BASE}/quarantine/${id}`, { method: 'DELETE' })
export const clearRemovedQuarantine = (jobId?: number) =>
  request<void>(`${BASE}/quarantine/clear-removed${jobId != null ? `?job_id=${jobId}` : ''}`, { method: 'POST' })

// Mounts
export const listMounts = () => request<Mount[]>(`${BASE}/mounts`)
export const getMount = (id: number) => request<Mount>(`${BASE}/mounts/${id}`)
export const createMount = (data: MountInput) =>
  request<Mount>(`${BASE}/mounts`, { method: 'POST', body: JSON.stringify(data) })
export const updateMount = (id: number, data: MountInput) =>
  request<Mount>(`${BASE}/mounts/${id}`, { method: 'PUT', body: JSON.stringify(data) })
export const deleteMount = (id: number) =>
  request<void>(`${BASE}/mounts/${id}`, { method: 'DELETE' })
export const testMount = (id: number) =>
  request<{ ok: boolean; error?: string }>(`${BASE}/mounts/${id}/test`, { method: 'POST' })

// Settings
export const getSettings = () =>
  request<AppSettings>(`${BASE}/settings`)
export const updateSettings = (data: Pick<AppSettings, 'versions_to_keep' | 'quarantine_retention_days' | 'audit_log_retention_days'>) =>
  request<AppSettings>(`${BASE}/settings`, { method: 'PUT', body: JSON.stringify(data) })

// Fetches a URL with auth headers and returns the raw Response.
// Used for file downloads where the caller needs the Blob rather than JSON.
async function requestRaw(path: string): Promise<Response> {
  const token = localStorage.getItem('token')
  const headers: Record<string, string> = {}
  if (token) headers['Authorization'] = `Bearer ${token}`
  const res = await fetch(path, { headers })
  if (res.status === 401) {
    localStorage.removeItem('token')
    window.dispatchEvent(new Event('auth:expired'))
    throw new ApiError('unauthorized', 'Session expired')
  }
  if (!res.ok) {
    let code = 'unknown'; let message = res.statusText
    try { const b = await res.json() as { code?: string; error?: string }; code = b.code ?? code; message = b.error ?? message } catch { /* ignore */ }
    throw new ApiError(code, message)
  }
  return res
}

// Audit log
export const listAuditLog = (params?: { job_id?: number; event?: string; limit?: number; offset?: number }) => {
  const q = new URLSearchParams()
  if (params?.job_id != null) q.set('job_id', String(params.job_id))
  if (params?.event) q.set('event', params.event)
  if (params?.limit) q.set('limit', String(params.limit))
  if (params?.offset) q.set('offset', String(params.offset))
  const qs = q.toString()
  return request<AuditEntry[]>(`${BASE}/audit${qs ? `?${qs}` : ''}`)
}

export const exportAuditLog = async (format: 'csv' | 'json', jobId?: number): Promise<void> => {
  const q = new URLSearchParams({ format })
  if (jobId != null) q.set('job_id', String(jobId))
  const res = await requestRaw(`${BASE}/audit/export?${q.toString()}`)
  const blob = await res.blob()
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `audit_log.${format}`
  document.body.appendChild(a)
  a.click()
  document.body.removeChild(a)
  URL.revokeObjectURL(url)
}

// Browse (directory listing)
export const browseDir = (path: string, mountId?: number): Promise<BrowseResponse> => {
  const q = new URLSearchParams()
  q.set('path', path)
  if (mountId != null) q.set('mount_id', String(mountId))
  return request<BrowseResponse>(`${BASE}/browse?${q.toString()}`)
}

// Users
export const listUsers = () => request<User[]>(`${BASE}/users`)
export const createUser = (data: { username: string; password: string; role: string }) =>
  request<User>(`${BASE}/users`, { method: 'POST', body: JSON.stringify(data) })
export const updateUser = (id: number, data: Partial<User & { password?: string }>) =>
  request<User>(`${BASE}/users/${id}`, { method: 'PUT', body: JSON.stringify(data) })
export const deleteUser = (id: number) =>
  request<void>(`${BASE}/users/${id}`, { method: 'DELETE' })
