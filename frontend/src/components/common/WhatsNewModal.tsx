import { useState, useEffect } from 'react'
import { Link } from 'react-router-dom'
import { X } from 'lucide-react'

// AGORA-473: moved on for v6.0.0 so members who dismissed the v5.0.0 list see
// the new one once.
const SEEN_KEY = 'agora_seen_v6_0_0'

// AGORA-388: a brand-new account has just been through the getting started
// wizard, so the auto-shown What's New would only repeat it. Finishing or
// skipping the wizard marks the current version as seen, for new accounts
// only: a returning member still gets it (AGORA-393).
export function markWhatsNewSeen() {
  try { localStorage.setItem(SEEN_KEY, '1') } catch { /* storage unavailable */ }
}

const FEATURES = [
  {
    emoji: '🔀',
    title: 'Move to Agora',
    desc: 'Bring a Mastodon or other Fediverse account here, with its followers. Add your old account in Settings, then start the move from it.',
    link: '/settings?tab=migration',
    linkText: 'Open Migration →',
  },
  {
    emoji: '📤',
    title: 'Move away',
    desc: 'Move your Agora account to another account on the Fediverse. You are shown what the move costs before you confirm, and this account stays as a redirect to the new one.',
    link: '/settings?tab=migration',
    linkText: 'Open Migration →',
  },
  {
    emoji: '📋',
    title: 'Keep who you follow',
    desc: 'Import the accounts you follow from a Mastodon export and watch it work through the list. Export your own list to take it somewhere else.',
    link: '/settings?tab=migration',
    linkText: 'Import a list →',
  },
  {
    emoji: '🗂️',
    title: 'Bring your old posts',
    desc: 'Import your public posts from a Mastodon archive, with their pictures and original dates. They do not reach your followers or anyone\'s feed as new.',
    link: '/settings?tab=migration',
    linkText: 'Import your posts →',
  },
  {
    emoji: '➡️',
    title: 'When someone you follow moves',
    desc: 'You follow their new account automatically and get a notification saying where they went. Friendships do not move, so if a friend moves to a new Agora account, send the new one a friend request.',
  },
]

interface Props {
  /** When true, show the modal regardless of localStorage (manual trigger). */
  forceShow?: boolean
  onClose?: () => void
}

export default function WhatsNewModal({ forceShow, onClose }: Props = {}) {
  const [visible, setVisible] = useState(false)

  useEffect(() => {
    if (!localStorage.getItem(SEEN_KEY)) {
      setVisible(true)
    }
  }, [])

  // Respond to external force-show without touching localStorage
  useEffect(() => {
    if (forceShow) setVisible(true)
  }, [forceShow])

  const dismiss = () => {
    // Only set the key on the first-time auto-show, not on manual triggers
    if (!localStorage.getItem(SEEN_KEY)) {
      localStorage.setItem(SEEN_KEY, '1')
    }
    setVisible(false)
    onClose?.()
  }

  if (!visible) return null

  return (
    <div className="fixed inset-0 bg-black/60 z-50 flex items-center justify-center p-4"
      onClick={dismiss}>
      <div
        className="bg-white dark:bg-agora-800 rounded-2xl shadow-2xl w-full max-w-lg max-h-[85vh] flex flex-col"
        onClick={e => e.stopPropagation()}
      >
        {/* Header */}
        <div className="flex items-center justify-between px-6 pt-6 pb-3">
          <div>
            <div className="text-xs font-semibold text-agora-500 uppercase tracking-wide mb-1">v6.0.0</div>
            <h2 className="text-xl font-bold text-agora-900 dark:text-agora-100">What's New in Agora</h2>
          </div>
          <button onClick={dismiss} className="text-agora-400 hover:text-agora-600 transition-colors ml-4 flex-shrink-0">
            <X size={20} />
          </button>
        </div>

        {/* Feature cards */}
        <div className="overflow-y-auto flex-1 px-6 pb-2 space-y-3">
          {FEATURES.map((f, i) => (
            <div key={i} className="flex gap-3 bg-agora-50 dark:bg-agora-700/50 rounded-xl p-3">
              <span className="text-2xl flex-shrink-0 w-8 text-center">{f.emoji}</span>
              <div className="min-w-0">
                <p className="font-semibold text-sm text-agora-800 dark:text-agora-100">{f.title}</p>
                <p className="text-xs text-agora-500 dark:text-agora-400 mt-0.5">{f.desc}</p>
                {f.link && (
                  <Link to={f.link} onClick={dismiss}
                    className="text-xs text-agora-600 dark:text-agora-400 hover:underline mt-1 inline-block">
                    {f.linkText}
                  </Link>
                )}
              </div>
            </div>
          ))}
        </div>

        {/* Footer */}
        <div className="px-6 py-4 border-t border-agora-100 dark:border-agora-700 flex items-center justify-between">
          <a href="/docs#user/index" target="_blank" rel="noopener noreferrer"
            className="text-xs text-agora-400 hover:text-agora-600 hover:underline">
            Read the full user guide →
          </a>
          <button onClick={dismiss} className="btn-primary text-sm">
            Got it!
          </button>
        </div>
      </div>
    </div>
  )
}
