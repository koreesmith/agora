import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { AlertTriangle, ArrowRightCircle, Check, Copy, Download, Upload, X } from 'lucide-react'
import { migrationApi } from '../../api'

/**
 * Account migration (AGORA-471): moving a Fediverse account into this one, and
 * moving this account out to another.
 *
 * What moving costs, and what is allowed when, comes from the server
 * (/users/me/move) rather than being written here, so the web and the app say
 * the same thing and a rule changed on the server is not contradicted by this
 * page.
 */

interface Alias { actor_url: string; handle: string }
interface MoveWarning { id: string; text: string }
interface MoveStatus {
  moved: boolean
  moved_to_actor_url?: string
  moved_to_handle?: string
  moved_at?: string
  can_move: boolean
  next_move_allowed_at?: string
  your_handle: string
  username: string
  warnings: MoveWarning[]
}
interface ReportRow { acct: string; result: string; detail?: string }
interface ImportReport {
  id: string
  running: boolean
  total: number
  counts: Record<string, number>
  requested: ReportRow[]
  problems: ReportRow[]
  created_at: string
  finished_at?: string
}

const errorOf = (e: any, fallback = 'Something went wrong. Try again.') =>
  e?.response?.data?.error || fallback

const formatDate = (at?: string) => (at ? new Date(at).toLocaleDateString(undefined, { dateStyle: 'long' }) : '')

// How each outcome of an import line reads, in the order they are listed.
const COUNT_LABELS: [string, string][] = [
  ['followed', 'Following now'],
  ['requested', 'Waiting for approval'],
  ['already', 'Already following'],
  ['skipped', 'Skipped'],
  ['not_found', 'Not found'],
  ['failed', 'Could not follow'],
  ['invalid', 'Not an address'],
  ['queued', 'Still to check'],
]

export default function AccountMigrationPanel() {
  const qc = useQueryClient()

  const { data: status } = useQuery<MoveStatus>({
    queryKey: ['migration-move'],
    queryFn: () => migrationApi.moveStatus().then(r => r.data),
  })

  return (
    <div className="space-y-4">
      <MovingHere yourHandle={status?.your_handle} />
      <FollowList />
      <PostHistory />
      <MovingAway status={status} onMoved={() => qc.invalidateQueries({ queryKey: ['migration-move'] })} />
    </div>
  )
}

// ── Moving to this account ───────────────────────────────────────────────────

function CopyButton({ text }: { text: string }) {
  const [copied, setCopied] = useState(false)
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text)
      setCopied(true)
      setTimeout(() => setCopied(false), 1500)
    } catch {
      // Clipboard can be blocked; the handle is still on screen to select.
    }
  }
  return (
    <button onClick={copy} className="btn-ghost p-1" title="Copy" aria-label="Copy">
      {copied ? <Check size={14} className="text-green-600" /> : <Copy size={14} />}
    </button>
  )
}

function MovingHere({ yourHandle }: { yourHandle?: string }) {
  const qc = useQueryClient()
  const [handle, setHandle] = useState('')
  const [err, setErr] = useState('')

  const { data } = useQuery<{ aliases: Alias[]; max: number }>({
    queryKey: ['migration-aliases'],
    queryFn: () => migrationApi.listAliases().then(r => r.data),
  })
  const aliases = data?.aliases ?? []
  const max = data?.max ?? 4

  const add = useMutation({
    mutationFn: (h: string) => migrationApi.addAlias(h),
    onSuccess: res => {
      qc.setQueryData(['migration-aliases'], res.data)
      setHandle('')
      setErr('')
    },
    onError: e => setErr(errorOf(e)),
  })
  const remove = useMutation({
    mutationFn: (actorUrl: string) => migrationApi.removeAlias(actorUrl),
    onSuccess: res => {
      qc.setQueryData(['migration-aliases'], res.data)
      setErr('')
    },
    onError: e => setErr(errorOf(e)),
  })

  return (
    <div className="card p-4 space-y-4">
      <div>
        <h3 className="font-semibold">Moving to this account</h3>
        <p className="text-sm text-agora-500">
          Bring a Mastodon or other Fediverse account here, with its followers.
        </p>
      </div>

      <ol className="text-sm text-agora-600 dark:text-agora-300 space-y-2 list-decimal list-inside">
        <li>Add your old account below. This tells other servers it is really you.</li>
        <li>
          On your old account, start a move to{' '}
          {yourHandle ? (
            <span className="inline-flex items-center gap-1 font-mono text-agora-800 dark:text-agora-100">
              {yourHandle}<CopyButton text={yourHandle} />
            </span>
          ) : 'this account'}
          . In Mastodon: Preferences, Account, Move to a different account.
        </li>
        <li>Your followers move over on their own, if their server supports moving accounts.</li>
        <li>Import the accounts you follow, using the list from your old account (below).</li>
      </ol>

      <div className="space-y-2">
        <label className="label">Your other accounts</label>
        {aliases.length === 0 && <p className="text-sm text-agora-400">None added yet.</p>}
        {aliases.map(a => (
          <div key={a.actor_url} className="flex items-center justify-between gap-2 rounded-lg bg-agora-50 dark:bg-agora-900/40 px-3 py-2">
            <div className="min-w-0">
              <p className="text-sm font-medium break-all">{a.handle || a.actor_url}</p>
            </div>
            <button
              onClick={() => remove.mutate(a.actor_url)}
              disabled={remove.isPending}
              className="btn-ghost p-1 text-agora-500"
              title="Remove"
              aria-label={`Remove ${a.handle || a.actor_url}`}
            >
              <X size={16} />
            </button>
          </div>
        ))}

        {aliases.length < max && (
          <form
            className="flex gap-2"
            onSubmit={e => { e.preventDefault(); if (handle.trim()) add.mutate(handle.trim()) }}
          >
            <input
              className="input"
              value={handle}
              onChange={e => setHandle(e.target.value)}
              placeholder="you@mastodon.social"
              aria-label="Old account"
              autoCapitalize="none"
              autoCorrect="off"
            />
            <button type="submit" className="btn-primary whitespace-nowrap" disabled={add.isPending || !handle.trim()}>
              {add.isPending ? 'Checking...' : 'Add'}
            </button>
          </form>
        )}
        <p className="text-xs text-agora-400">{aliases.length} of {max} used.</p>
        {err && <p className="text-sm text-red-600">{err}</p>}
      </div>
    </div>
  )
}

// ── The follow list: import and export ───────────────────────────────────────

function FollowList() {
  const qc = useQueryClient()
  const [file, setFile] = useState<File | null>(null)
  const [err, setErr] = useState('')

  const { data } = useQuery<{ import: ImportReport | null }>({
    queryKey: ['migration-import'],
    queryFn: () => migrationApi.importStatus().then(r => r.data),
    // An import runs in the background and can take minutes, so follow it.
    refetchInterval: query => (query.state.data?.import?.running ? 3000 : false),
  })
  const report = data?.import ?? null

  const upload = useMutation({
    mutationFn: (f: File) => migrationApi.importFollowing(f),
    onSuccess: () => {
      setFile(null)
      setErr('')
      qc.invalidateQueries({ queryKey: ['migration-import'] })
    },
    onError: e => setErr(errorOf(e, 'Upload failed. Try again.')),
  })

  const exportList = async () => {
    try {
      const res = await migrationApi.exportFollowing()
      const url = URL.createObjectURL(res.data)
      const a = document.createElement('a')
      a.href = url
      a.download = 'following_accounts.csv'
      a.click()
      URL.revokeObjectURL(url)
    } catch (e) {
      setErr(errorOf(e, 'Could not download the list.'))
    }
  }

  const done = report ? report.total - (report.counts.queued ?? 0) : 0

  return (
    <div className="card p-4 space-y-4">
      <div>
        <h3 className="font-semibold">Accounts you follow</h3>
        <p className="text-sm text-agora-500">
          Moving carries your followers, but not who you follow. Bring that list across as a file.
        </p>
      </div>

      <div className="space-y-2">
        <label className="label">Import a list</label>
        <p className="text-xs text-agora-500">
          Use the follows file from Mastodon (Preferences, Import and export, Export, Follows). Accounts
          that ask for approval will show as waiting.
        </p>
        <div className="flex flex-wrap items-center gap-2">
          <input
            type="file"
            accept=".csv,text/csv"
            onChange={e => { setFile(e.target.files?.[0] ?? null); setErr('') }}
            className="text-sm"
            aria-label="Follow list file"
          />
          <button
            onClick={() => file && upload.mutate(file)}
            disabled={!file || upload.isPending || !!report?.running}
            className="btn-primary flex items-center gap-1.5"
          >
            <Upload size={14} /> {upload.isPending ? 'Uploading...' : 'Import'}
          </button>
        </div>
        {err && <p className="text-sm text-red-600">{err}</p>}
      </div>

      {report && (
        <div className="space-y-3 rounded-lg bg-agora-50 dark:bg-agora-900/40 p-3">
          <div className="flex items-center justify-between text-sm">
            <p className="font-medium">
              {report.running
                ? `Importing: ${done} of ${report.total} checked`
                : `Last import: ${report.total} ${report.total === 1 ? 'account' : 'accounts'}`}
            </p>
            <p className="text-xs text-agora-400">{formatDate(report.finished_at || report.created_at)}</p>
          </div>
          {report.running && (
            <div className="h-1.5 rounded-full bg-agora-200 dark:bg-agora-700 overflow-hidden" role="progressbar"
              aria-valuemin={0} aria-valuemax={report.total} aria-valuenow={done}>
              <div className="h-full bg-agora-600" style={{ width: `${report.total ? (done / report.total) * 100 : 0}%` }} />
            </div>
          )}
          <dl className="grid grid-cols-2 gap-x-4 gap-y-1 text-sm">
            {COUNT_LABELS.filter(([k]) => (report.counts[k] ?? 0) > 0).map(([k, label]) => (
              <div key={k} className="flex justify-between">
                <dt className="text-agora-500">{label}</dt>
                <dd className="font-medium">{report.counts[k]}</dd>
              </div>
            ))}
          </dl>

          {report.requested.length > 0 && (
            <ReportList title="Waiting for approval" rows={report.requested} note="These accounts review followers. You will follow them once they accept." />
          )}
          {report.problems.length > 0 && <ReportList title="Needs a look" rows={report.problems} showDetail />}
        </div>
      )}

      <div className="space-y-2">
        <label className="label">Export your list</label>
        <p className="text-xs text-agora-500">
          Download the Fediverse accounts you follow, to import on another server.
        </p>
        <button onClick={exportList} className="btn-secondary flex items-center gap-1.5">
          <Download size={14} /> Download list (CSV)
        </button>
      </div>
    </div>
  )
}

function ReportList({ title, rows, note, showDetail }: { title: string; rows: ReportRow[]; note?: string; showDetail?: boolean }) {
  return (
    <details className="text-sm">
      <summary className="cursor-pointer font-medium">{title} ({rows.length})</summary>
      {note && <p className="text-xs text-agora-500 mt-1">{note}</p>}
      <ul className="mt-1 space-y-0.5 max-h-48 overflow-y-auto">
        {rows.map((r, i) => (
          <li key={`${r.acct}-${i}`} className="break-all">
            <span className="font-mono">{r.acct}</span>
            {showDetail && r.detail && <span className="text-agora-500">: {r.detail}</span>}
          </li>
        ))}
      </ul>
    </details>
  )
}

// ── Post history ─────────────────────────────────────────────────────────────

interface PostImportReport {
  id: string
  status: 'extracting' | 'running' | 'done' | 'failed'
  running: boolean
  message?: string
  total: number
  counts: Record<string, number>
  left_out: Record<string, number>
  problems: { source: string; result: string; detail?: string }[]
  created_at: string
  finished_at?: string
}

const LEFT_OUT_LABELS: Record<string, string> = {
  boost: 'boosts',
  reply: 'replies',
  'not public': 'posts that were not public',
  poll: 'polls',
  other: 'other items',
  unreadable: 'items that could not be read',
}

function PostHistory() {
  const qc = useQueryClient()
  const [file, setFile] = useState<File | null>(null)
  const [progress, setProgress] = useState(0)
  const [err, setErr] = useState('')

  const { data } = useQuery<{ import: PostImportReport | null }>({
    queryKey: ['migration-post-import'],
    queryFn: () => migrationApi.postImportStatus().then(r => r.data),
    // Unpacking and importing run in the background and can take a while.
    refetchInterval: query => (query.state.data?.import?.running ? 3000 : false),
  })
  const report = data?.import ?? null

  const upload = useMutation({
    mutationFn: (f: File) => migrationApi.importPosts(f, setProgress),
    onSuccess: () => {
      setFile(null)
      setProgress(0)
      setErr('')
      qc.invalidateQueries({ queryKey: ['migration-post-import'] })
    },
    onError: e => { setProgress(0); setErr(errorOf(e, 'Upload failed. Try again.')) },
  })

  const done = report ? report.total - (report.counts.queued ?? 0) : 0
  const leftOut = report ? Object.entries(report.left_out ?? {}).filter(([, n]) => n > 0) : []

  return (
    <div className="card p-4 space-y-4">
      <div>
        <h3 className="font-semibold">Your old posts</h3>
        <p className="text-sm text-agora-500">
          Bring your public posts from Mastodon onto this account, with their original dates.
        </p>
      </div>

      <div className="space-y-2">
        <label className="label">Import a Mastodon archive</label>
        <p className="text-xs text-agora-500">
          In Mastodon, request your archive (Preferences, Import and export, Request your archive), then choose the
          file you download. Only your own public posts that are not replies are brought in, with their pictures.
          Videos, boosts, polls and replies are left out. They do not reach your followers, Bluesky or anyone&apos;s
          feed as new, and the old links, replies and likes stay behind.
        </p>
        <p className="text-xs text-agora-500">
          A large archive can be too big to send. You can unpack it and choose just its <span className="font-mono">outbox.json</span>
          {' '}to bring in the text of your posts without the pictures.
        </p>
        <div className="flex flex-wrap items-center gap-2">
          <input
            type="file"
            accept=".gz,.tgz,.tar,.json,application/gzip,application/json"
            onChange={e => { setFile(e.target.files?.[0] ?? null); setErr('') }}
            className="text-sm"
            aria-label="Mastodon archive"
          />
          <button
            onClick={() => file && upload.mutate(file)}
            disabled={!file || upload.isPending || !!report?.running}
            className="btn-primary flex items-center gap-1.5"
          >
            <Upload size={14} /> {upload.isPending ? `Uploading ${Math.round(progress * 100)}%` : 'Import'}
          </button>
        </div>
        {err && <p className="text-sm text-red-600">{err}</p>}
      </div>

      {report && (
        <div className="space-y-3 rounded-lg bg-agora-50 dark:bg-agora-900/40 p-3">
          <div className="flex items-center justify-between text-sm">
            <p className="font-medium">
              {report.status === 'extracting' && 'Unpacking the archive...'}
              {report.status === 'running' && `Importing: ${done} of ${report.total} posts`}
              {report.status === 'done' && `Last import: ${report.total} ${report.total === 1 ? 'post' : 'posts'} found`}
              {report.status === 'failed' && 'The last import did not finish'}
            </p>
            <p className="text-xs text-agora-400">{formatDate(report.finished_at || report.created_at)}</p>
          </div>
          {report.status === 'failed' && report.message && <p className="text-sm text-red-600">{report.message}</p>}
          {report.status === 'running' && (
            <div className="h-1.5 rounded-full bg-agora-200 dark:bg-agora-700 overflow-hidden" role="progressbar"
              aria-valuemin={0} aria-valuemax={report.total} aria-valuenow={done}>
              <div className="h-full bg-agora-600" style={{ width: `${report.total ? (done / report.total) * 100 : 0}%` }} />
            </div>
          )}
          {report.total > 0 && (
            <dl className="grid grid-cols-2 gap-x-4 gap-y-1 text-sm">
              {([['imported', 'Imported'], ['already', 'Already here'], ['skipped', 'Skipped'], ['failed', 'Could not import'], ['queued', 'Still to do']] as [string, string][])
                .filter(([k]) => (report.counts[k] ?? 0) > 0).map(([k, label]) => (
                  <div key={k} className="flex justify-between">
                    <dt className="text-agora-500">{label}</dt>
                    <dd className="font-medium">{report.counts[k]}</dd>
                  </div>
                ))}
            </dl>
          )}
          {leftOut.length > 0 && (
            <p className="text-xs text-agora-500">
              Left out: {leftOut.map(([k, n]) => `${n} ${LEFT_OUT_LABELS[k] ?? k}`).join(', ')}.
            </p>
          )}
          {report.problems.length > 0 && (
            <details className="text-sm">
              <summary className="cursor-pointer font-medium">Needs a look ({report.problems.length})</summary>
              <ul className="mt-1 space-y-0.5 max-h-48 overflow-y-auto">
                {report.problems.map((p, i) => (
                  <li key={`${p.source}-${i}`} className="break-all">
                    <span className="font-mono text-xs">{p.source}</span>
                    {p.detail && <span className="text-agora-500">: {p.detail}</span>}
                  </li>
                ))}
              </ul>
            </details>
          )}
        </div>
      )}
    </div>
  )
}

// ── Moving away from this account ────────────────────────────────────────────

function MovingAway({ status, onMoved }: { status?: MoveStatus; onMoved: () => void }) {
  const [handle, setHandle] = useState('')
  const [confirm, setConfirm] = useState('')
  const [err, setErr] = useState('')

  const move = useMutation({
    mutationFn: () => migrationApi.startMove(handle.trim(), confirm.trim()),
    onSuccess: () => {
      setHandle('')
      setConfirm('')
      setErr('')
      onMoved()
    },
    onError: e => setErr(errorOf(e)),
  })

  if (!status) return null

  const typedRight = confirm.trim().toLowerCase() === status.username.toLowerCase()
  const nextDate = formatDate(status.next_move_allowed_at)

  return (
    <div className="card p-4 space-y-4 border-red-200 dark:border-red-800">
      <div>
        <h3 className="font-semibold text-red-600">Moving away from this account</h3>
        <p className="text-sm text-agora-500">
          Move this account to another account on the Fediverse, such as Mastodon. This account stays
          here as a redirect that points to the new one.
        </p>
      </div>

      {status.moved && (
        <div className="flex items-start gap-3 rounded-lg bg-sky-50 dark:bg-sky-900/20 border border-sky-200 dark:border-sky-800 p-3 text-sm">
          <ArrowRightCircle size={18} className="text-sky-600 shrink-0 mt-0.5" />
          <div className="min-w-0">
            <p className="font-medium">
              Moved to{' '}
              <a href={status.moved_to_actor_url} target="_blank" rel="noopener noreferrer" className="underline break-all">
                {status.moved_to_handle || status.moved_to_actor_url}
              </a>
            </p>
            <p className="text-agora-500">
              On {formatDate(status.moved_at)}.{' '}
              {status.can_move ? 'You can move again.' : `You can move again on ${nextDate}.`}
            </p>
            <p className="text-agora-500 mt-1">
              Keep this account. It is how other servers find out where you went.{' '}
              <Link to={`/profile/${status.username}`} className="underline">View it</Link>
            </p>
          </div>
        </div>
      )}

      {status.can_move && (
        <div className="space-y-4">
          <div className="space-y-1">
            <label className="label" htmlFor="move-handle">{status.moved ? 'Move again to' : 'New account'}</label>
            <input
              id="move-handle"
              className="input"
              value={handle}
              onChange={e => { setHandle(e.target.value); setErr('') }}
              placeholder="you@mastodon.social"
              autoCapitalize="none"
              autoCorrect="off"
            />
            <p className="text-xs text-agora-500">
              First, on the new account, add{' '}
              <span className="font-mono text-agora-700 dark:text-agora-200">{status.your_handle}</span>{' '}
              as an alias (in Mastodon: Preferences, Account, Moving from a different account). The move will
              not start until it is there.
            </p>
          </div>

          <div className="rounded-lg border border-amber-300 dark:border-amber-700 bg-amber-50 dark:bg-amber-900/20 p-3 space-y-2">
            <p className="text-sm font-semibold flex items-center gap-1.5 text-amber-800 dark:text-amber-300">
              <AlertTriangle size={16} /> Before you move
            </p>
            <ul className="text-sm space-y-1.5 list-disc list-inside text-agora-700 dark:text-agora-200">
              {status.warnings.map(w => <li key={w.id}>{w.text}</li>)}
            </ul>
          </div>

          <div className="space-y-1">
            <label className="label" htmlFor="move-confirm">
              Type your username, <span className="font-mono">{status.username}</span>, to confirm
            </label>
            <input
              id="move-confirm"
              className="input"
              value={confirm}
              onChange={e => { setConfirm(e.target.value); setErr('') }}
              autoCapitalize="none"
              autoCorrect="off"
            />
          </div>

          {err && <p className="text-sm text-red-600">{err}</p>}

          <button
            onClick={() => move.mutate()}
            disabled={move.isPending || !handle.trim() || !typedRight}
            className="btn-danger"
          >
            {move.isPending ? 'Moving...' : 'Move my account'}
          </button>
        </div>
      )}
    </div>
  )
}
