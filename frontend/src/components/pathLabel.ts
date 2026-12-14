import type { Mount } from '../api/types'

// How a job's source or destination reads in the UI. A mount path is shown
// with the mount's name, e.g. "[NAS - Filing] Puckrins Filing", or
// "[NAS - Filing] /" for the mount's root, so a job on a mount never shows a
// bare sub-path or a blank. Falls back to "Mount 3" while the mounts list is
// loading or if the mount has been deleted.
export function pathLabel(path: string, mountId: number | null | undefined, mounts: Mount[]): string {
  if (mountId != null) {
    const mount = mounts.find(m => m.id === mountId)
    const name = mount ? mount.name : `Mount ${mountId}`
    return `[${name}] ${path || '/'}`
  }
  return path || '—'
}
