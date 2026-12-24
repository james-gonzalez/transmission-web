import { useEffect, useState } from 'react'
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Badge } from '@/components/ui/badge'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { getSeeding } from '@/api/client'
import type { SeedingSummary } from '@/api/types'
import { formatBytes } from '@/lib/format'
import { cn } from '@/lib/utils'

interface TrackersDialogProps {
  open: boolean
  onClose: () => void
}

function ratio(value: number | null): string {
  return value === null ? '∞' : value.toFixed(2)
}

function Stat({ label, value }: { label: string; value: string | number }) {
  return (
    <div className="flex flex-col rounded-md border border-border p-2">
      <span className="text-lg font-semibold tabular-nums">{value}</span>
      <span className="text-xs text-muted-foreground">{label}</span>
    </div>
  )
}

export function TrackersDialog({ open, onClose }: TrackersDialogProps) {
  const [data, setData] = useState<SeedingSummary | null>(null)
  const [error, setError] = useState<string | null>(null)

  useEffect(() => {
    if (!open) return
    setData(null)
    setError(null)
    getSeeding()
      .then(setData)
      .catch((err) => setError(err instanceof Error ? err.message : 'Error loading trackers'))
  }, [open])

  return (
    <Dialog open={open} onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>Trackers</DialogTitle>
        </DialogHeader>
        {error && <p className="text-sm text-destructive">{error}</p>}
        {!error && !data && <p className="text-sm text-muted-foreground">Loading...</p>}
        {data && (
          <div className="flex flex-col gap-5">
            <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
              <Stat label="Overall ratio" value={ratio(data.total.ratio)} />
              <Stat label="Uploaded" value={formatBytes(data.total.uploaded)} />
              <Stat label="Downloaded" value={formatBytes(data.total.downloaded)} />
              <Stat label="Torrents" value={data.total.count} />
            </div>

            <section>
              <h4 className="mb-1 text-sm font-semibold text-primary">By tracker</h4>
              <Table className="tabular-nums">
                <TableHeader>
                  <TableRow>
                    <TableHead>Tracker</TableHead>
                    <TableHead className="text-right">Torrents</TableHead>
                    <TableHead className="text-right">Uploaded</TableHead>
                    <TableHead className="text-right">Downloaded</TableHead>
                    <TableHead className="text-right">Ratio</TableHead>
                    <TableHead className="text-right">Below 1.0</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {data.sites.map((s) => (
                    <TableRow key={s.site}>
                      <TableCell>
                        {s.site}{' '}
                        {s.private && (
                          <Badge variant="secondary" className="ml-1">
                            private
                          </Badge>
                        )}
                      </TableCell>
                      <TableCell className="text-right">{s.count}</TableCell>
                      <TableCell className="text-right">{formatBytes(s.uploaded)}</TableCell>
                      <TableCell className="text-right">{formatBytes(s.downloaded)}</TableCell>
                      <TableCell
                        className={cn('text-right', s.private && s.ratio !== null && s.ratio < 1 && 'text-warning')}
                      >
                        {ratio(s.ratio)}
                      </TableCell>
                      <TableCell className="text-right">{s.low}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </section>

            <section>
              <h4 className="mb-1 text-sm font-semibold text-primary">Private: still owed seeding</h4>
              <p className="mb-2 text-xs text-muted-foreground">
                Complete, below ratio 1.0, and inside the site's minimum seed time. Ratios are the client's; the
                tracker's own figure can lag behind.
              </p>
              {data.mustSeed.length === 0 ? (
                <p className="text-sm text-muted-foreground">
                  Nothing owed: every private torrent has reached ratio 1.0 or its site's minimum seed time.
                </p>
              ) : (
                <Table className="tabular-nums">
                  <TableHeader>
                    <TableRow>
                      <TableHead>Torrent</TableHead>
                      <TableHead>Tracker</TableHead>
                      <TableHead className="text-right">Ratio</TableHead>
                      <TableHead className="text-right">Rule</TableHead>
                      <TableHead className="text-right">Days left</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {data.mustSeed.map((m) => (
                      <TableRow key={`${m.site}/${m.name}`}>
                        <TableCell className="max-w-72 truncate" title={m.name}>
                          {m.name}
                        </TableCell>
                        <TableCell className="text-muted-foreground">{m.site}</TableCell>
                        <TableCell className="text-right">{m.ratio.toFixed(2)}</TableCell>
                        <TableCell className="text-right text-muted-foreground">{m.minDays}d</TableCell>
                        <TableCell className="text-right">{m.daysLeft.toFixed(1)}</TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              )}
            </section>

            {data.errors.length > 0 && (
              <section>
                <h4 className="mb-1 text-sm font-semibold text-primary">Tracker errors</h4>
                <Table>
                  <TableBody>
                    {data.errors.map((e) => (
                      <TableRow key={`${e.site}/${e.name}`}>
                        <TableCell className="max-w-72 truncate" title={e.name}>
                          {e.name}
                        </TableCell>
                        <TableCell className="text-muted-foreground">{e.site}</TableCell>
                        <TableCell className="text-destructive">{e.error}</TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </section>
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}
