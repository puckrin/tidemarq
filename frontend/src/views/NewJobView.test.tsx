import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ToastProvider } from '../components/Toast'
import { NewJobView } from './NewJobView'
import { ApiError, previewSchedule } from '../api/client'
import type { Job } from '../api/types'

// The API omits `rules` when a job has no filter rules (Go omitempty), e.g.
// a job with only "exclude hidden files" ticked. Editing such a job used to
// blank the page at the filters step.
const job = {
  id: 3,
  name: 'Film - Server Backup to Main',
  source_path: 'Film',
  destination_path: '/mnt/share1',
  source_mount_id: 3,
  dest_mount_id: null,
  mode: 'one-way-mirror',
  status: 'paused',
  bandwidth_limit_kb: 0,
  conflict_strategy: 'ask-user',
  cron_schedule: '',
  watch_enabled: false,
  full_checksum: false,
  hash_algo: 'blake3',
  use_delta: false,
  delta_block_size: 0,
  delta_min_bytes: 0,
  filters: { exclude_hidden: true },
  quarantine_location: 'destination',
  last_run_at: null,
  last_error: null,
  created_at: '2026-12-09T21:00:00Z',
  updated_at: '2026-12-09T21:00:00Z',
} as unknown as Job

vi.mock('../api/client', async (importOriginal) => ({
  ApiError:   (await importOriginal<typeof import('../api/client')>()).ApiError,
  getJob:     vi.fn(() => Promise.resolve(job)),
  listMounts: vi.fn().mockResolvedValue([]),
  browseDir:  vi.fn().mockResolvedValue([]),
  createJob:  vi.fn(),
  updateJob:  vi.fn(),
  previewSchedule: vi.fn(),
}))

// Stands in for GET /jobs/schedule-preview: accepts "0 2 * * *" and blank,
// rejects anything else the way the server does.
vi.mocked(previewSchedule).mockImplementation(async (schedule: string) => {
  if (schedule === '') return { schedule: '', timezone: 'UTC', next_runs: [] }
  if (schedule === '0 2 * * *') {
    return { schedule, timezone: 'UTC', next_runs: ['2026-12-15T02:00:00Z', '2026-12-16T02:00:00Z', '2026-12-17T02:00:00Z'] }
  }
  throw new ApiError('invalid_schedule', 'invalid cron schedule: the hour field "25" is not valid; use 0-23')
})

function renderEdit() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <NewJobView onNav={() => {}} editJobId={3} />
      </ToastProvider>
    </QueryClientProvider>,
  )
}

describe('NewJobView (edit)', () => {
  it('reaches the filters and review steps for a job whose filters have no rules list', async () => {
    renderEdit()
    const next = () => fireEvent.click(screen.getByRole('button', { name: /next/i }))

    await screen.findByDisplayValue('Film - Server Backup to Main')
    next(); next(); next() // step 1 → 4

    expect(screen.getByText(/Step 4/)).toBeInTheDocument()
    expect(screen.getByText(/No rules/)).toBeInTheDocument()

    next(); next() // → step 6 review
    expect(screen.getByText(/Step 6/)).toBeInTheDocument()
    expect(screen.getByText('exclude hidden')).toBeInTheDocument()
  })
})

describe('NewJobView cron schedule', () => {
  async function toScheduleStep() {
    renderEdit()
    await screen.findByDisplayValue('Film - Server Backup to Main')
    for (let i = 0; i < 4; i++) fireEvent.click(screen.getByRole('button', { name: /next/i }))
    expect(screen.getByText(/Step 5/)).toBeInTheDocument()
    return screen.getByLabelText(/cron schedule/i)
  }

  it('shows the error on the schedule step and blocks Next for a malformed schedule', async () => {
    const input = await toScheduleStep()
    fireEvent.change(input, { target: { value: '0 25 * * *' } })

    expect(await screen.findByText(/The hour field "25" is not valid/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /next/i })).toBeDisabled()
    expect(input).toHaveAttribute('aria-invalid', 'true')

    fireEvent.change(input, { target: { value: '' } })
    await waitFor(() => expect(screen.getByRole('button', { name: /next/i })).toBeEnabled())
  })

  it('previews the next runs and the server timezone for a valid schedule, trimming spaces', async () => {
    const input = await toScheduleStep()
    fireEvent.change(input, { target: { value: '  0 2 * * *  ' } })

    expect(await screen.findByText(/Next runs \(your time\)/)).toBeInTheDocument()
    expect(screen.getByText(/server's clock \(UTC\)/)).toBeInTheDocument()
    expect(vi.mocked(previewSchedule)).toHaveBeenLastCalledWith('0 2 * * *')
    expect(screen.getByRole('button', { name: /next/i })).toBeEnabled()
  })
})
