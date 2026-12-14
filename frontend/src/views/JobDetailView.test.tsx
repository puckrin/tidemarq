import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ToastProvider } from '../components/Toast'
import { JobDetailView } from './JobDetailView'
import { getJob, verifyJob } from '../api/client'
import type { Job } from '../api/types'

const baseJob = {
  id: 3,
  name: 'Film - Server Backup to Main',
  source_path: '/mnt/share1',
  destination_path: 'Film',
  source_mount_id: null,
  dest_mount_id: 3,
  mode: 'one-way-mirror',
  status: 'idle',
  bandwidth_limit_kb: 0,
  conflict_strategy: 'ask-user',
  cron_schedule: '',
  watch_enabled: false,
  full_checksum: false,
  hash_algo: 'blake3',
  use_delta: false,
  delta_block_size: 0,
  delta_min_bytes: 0,
  quarantine_location: 'destination',
  last_run_at: null,
  last_error: null,
  created_at: '2026-12-09T21:00:00Z',
  updated_at: '2026-12-09T21:00:00Z',
} as unknown as Job

vi.mock('../api/client', async (importOriginal) => ({
  ApiError:          (await importOriginal<typeof import('../api/client')>()).ApiError,
  getJob:            vi.fn(),
  runJob:            vi.fn().mockResolvedValue(undefined),
  verifyJob:         vi.fn().mockResolvedValue(undefined),
  pauseJob:          vi.fn(),
  resumeJob:         vi.fn(),
  deleteJob:         vi.fn(),
  listQuarantine:    vi.fn().mockResolvedValue([]),
  listConflicts:     vi.fn().mockResolvedValue([]),
  listVersionsByJob: vi.fn().mockResolvedValue([]),
  restoreVersion:    vi.fn(),
  listMounts:        vi.fn().mockResolvedValue([
    { id: 4, name: 'NAS - Filing' },
    { id: 5, name: 'Filling Backup on Main' },
  ]),
}))

function renderDetail(job: Job) {
  vi.mocked(getJob).mockResolvedValue(job)
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <JobDetailView jobId={job.id} onNav={() => {}} />
      </ToastProvider>
    </QueryClientProvider>,
  )
}

describe('JobDetailView verify', () => {
  beforeEach(() => vi.mocked(verifyJob).mockClear())

  it('asks for confirmation, warns about network reads, then starts a verify run', async () => {
    renderDetail(baseJob)
    fireEvent.click(await screen.findByRole('button', { name: /verify/i }))

    expect(screen.getByText('Verify destination?')).toBeInTheDocument()
    expect(screen.getByText(/including over the network/)).toBeInTheDocument()
    expect(verifyJob).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('button', { name: 'Start verify' }))
    await waitFor(() => expect(verifyJob).toHaveBeenCalledWith(3))
  })

  it('is not offered for two-way jobs', async () => {
    renderDetail({ ...baseJob, mode: 'two-way' } as Job)
    await screen.findByRole('button', { name: /run now/i })
    expect(screen.queryByRole('button', { name: /verify/i })).not.toBeInTheDocument()
  })

  it('is not offered while the job is running', async () => {
    renderDetail({ ...baseJob, status: 'running' } as Job)
    await screen.findAllByRole('button', { name: /stop/i })
    expect(screen.queryByRole('button', { name: /verify/i })).not.toBeInTheDocument()
  })
})

describe('JobDetailView configuration paths', () => {
  it('names the mount for a source or destination on a mount, including a mount root', async () => {
    renderDetail({
      ...baseJob,
      source_path: 'Puckrins Filing', source_mount_id: 4,
      destination_path: '',           dest_mount_id: 5,
    } as Job)
    expect(await screen.findByText('[NAS - Filing] Puckrins Filing')).toBeInTheDocument()
    expect(screen.getByText('[Filling Backup on Main] /')).toBeInTheDocument()
  })

  it('shows a local path unchanged', async () => {
    renderDetail(baseJob)
    expect(await screen.findByText('/mnt/share1')).toBeInTheDocument()
  })
})
