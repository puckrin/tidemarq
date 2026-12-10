import { runJob, getJob, ApiError } from './client'

function mockFetch(status: number, body: string) {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(body || null, { status })))
}

describe('api client request', () => {
  afterEach(() => vi.unstubAllGlobals())

  // run/verify/pause/resume answer 202 with no body. Parsing that as JSON
  // used to throw, so a job that had started was reported as a failure.
  it('treats an empty 202 response as success', async () => {
    mockFetch(202, '')
    await expect(runJob(1)).resolves.toBeUndefined()
  })

  it('parses a JSON body', async () => {
    mockFetch(200, '{"id":7,"name":"x"}')
    await expect(getJob(7)).resolves.toMatchObject({ id: 7, name: 'x' })
  })

  it('raises the server error message on failure', async () => {
    mockFetch(409, '{"error":"job is already running","code":"already_running"}')
    await expect(runJob(1)).rejects.toEqual(new ApiError('already_running', 'job is already running'))
  })
})
