import { render, screen, fireEvent } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ToastProvider } from '../components/Toast'
import { NewJobView } from './NewJobView'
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
}))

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
