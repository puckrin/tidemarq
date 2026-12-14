import { pathLabel } from './pathLabel'
import type { Mount } from '../api/types'

const mounts = [{ id: 4, name: 'NAS - Filing' }] as Mount[]

describe('pathLabel', () => {
  it('prefixes a mount path with the mount name', () => {
    expect(pathLabel('Puckrins Filing', 4, mounts)).toBe('[NAS - Filing] Puckrins Filing')
  })
  it('shows the mount root as /', () => {
    expect(pathLabel('', 4, mounts)).toBe('[NAS - Filing] /')
  })
  it('falls back to the mount id when the mount is not in the list', () => {
    expect(pathLabel('Film', 9, mounts)).toBe('[Mount 9] Film')
  })
  it('shows a local path as is, and a dash when empty', () => {
    expect(pathLabel('/mnt/share1', null, mounts)).toBe('/mnt/share1')
    expect(pathLabel('', undefined, mounts)).toBe('—')
  })
})
