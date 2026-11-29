import { useState } from 'react'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { notificationsApi, friendsApi } from '../api'
import { formatDistanceToNow } from 'date-fns'
import { Bell, Heart, MessageCircle, UserPlus, UserCheck, UserX, Repeat2, Users, CheckCircle, XCircle, PenLine, ShieldAlert, BookOpen, Globe, Cloud, AlertCircle, ArrowRightCircle } from 'lucide-react'
import FriendListModal from '../components/common/FriendListModal'
import { renderName } from '../components/feed/CommentsSection'
import { REACTION_MAP } from '../utils/reactions'

const typeIcon: Record<string, React.ReactNode> = {
  friend_request:        <UserPlus size={16} className="text-blue-500" />,
  friend_accepted:       <UserCheck size={16} className="text-green-500" />,
  post_like:             <Heart size={16} className="text-red-500" />,
  comment_like:          <Heart size={16} className="text-red-400" />,
  post_reaction:         <span style={{fontSize:15}}>✨</span>,
  comment_reaction:      <span style={{fontSize:15}}>✨</span>,
  post_comment:          <MessageCircle size={16} className="text-agora-500" />,
  post_repost:           <Repeat2 size={16} className="text-green-500" />,
  post_mention:          <MessageCircle size={16} className="text-blue-500" />,
  comment_reply:         <MessageCircle size={16} className="text-agora-600" />,
  user_post:             <Bell size={16} className="text-agora-500" />,
  wall_post:             <PenLine size={16} className="text-agora-500" />,
  wall_post_pending:     <PenLine size={16} className="text-amber-500" />,
  wall_post_approved:    <CheckCircle size={16} className="text-green-500" />,
  group_join_request:    <Users size={16} className="text-agora-500" />,
  group_join_approved:   <CheckCircle size={16} className="text-green-500" />,
  group_join_rejected:   <XCircle size={16} className="text-red-400" />,
  group_invite_accepted: <UserCheck size={16} className="text-green-500" />,
  new_report:            <ShieldAlert size={16} className="text-red-500" />,
  waitlist_join:         <UserPlus size={16} className="text-blue-500" />,
  page_post:             <BookOpen size={16} className="text-purple-500" />,
  group_tag:             <Users size={16} className="text-agora-500" />,
  page_member_invite:    <UserPlus size={16} className="text-agora-500" />,
  fediverse_post:        <Globe size={16} className="text-sky-500" />,
  atproto_post:          <Cloud size={16} className="text-sky-500" />,
  // AGORA-313: UserPlus marks these as follows the way friend_request does,
  // and the sky tint carries the "from another network" cue the two post
  // types above already use. The pair share an icon deliberately: which
  // network it came from is in the text, and friend_request/waitlist_join set
  // the precedent that near-related types can look alike.
  fediverse_follow:      <UserPlus size={16} className="text-sky-500" />,
  atproto_follow:        <UserPlus size={16} className="text-sky-500" />,
  // AGORA-469: someone you follow or are friends with moved to a new account.
  account_moved:         <ArrowRightCircle size={16} className="text-sky-500" />,

  // AGORA-314: admin-attention type, so it takes the amber tint new_report
  // and waitlist_join use rather than the sky one the "from another network"
  // types share. What matters here is that an admin should look at it, not
  // which network it came from.
  federation_request:    <Globe size={16} className="text-amber-500" />,

  // Custom domain handles (AGORA-287) — see systemNotifText below for why
  // these are their own shape rather than another "<actor> did a thing".
  custom_domain_live:     <CheckCircle size={16} className="text-green-500" />,
  custom_domain_verified: <Globe size={16} className="text-amber-500" />,
  custom_domain_failed:   <AlertCircle size={16} className="text-red-400" />,
  custom_domain_lost:     <AlertCircle size={16} className="text-red-500" />,
  custom_domain_rejected: <XCircle size={16} className="text-red-400" />,
}

// AGORA-287: custom domain notifications come from the instance itself, not
// from another person — there's no actor to name, and naming the admin who
// reviewed a request would only invite them to be argued with personally.
// They render as a whole sentence with the domain (carried in `data`) inlined,
// rather than the "<actor> <predicate>" shape every other type is built from.
const systemNotifText: Record<string, (domain: string) => string> = {
  custom_domain_live:     d => `${d} is verified and live — it's your handle on Bluesky now`,
  custom_domain_verified: d => `${d} is verified and waiting for an administrator to approve it`,
  custom_domain_failed:   d => `We couldn't verify ${d} — tap to see what went wrong`,
  custom_domain_lost:     d => `${d} stopped verifying, so your handle has gone back to the one this instance issued you`,
  custom_domain_rejected: d => `Your request to use ${d} as your handle was declined`,
  // AGORA-314: same shape and for the same reason: the "actor" is a server,
  // not a person, so there is no name to lead with and `data` carries the
  // domain.
  federation_request:     d => `${d} has started federating with this instance`,
}

const notifText: Record<string, string> = {
  friend_request:        'sent you a friend request',
  friend_accepted:       'accepted your friend request',
  post_like:             'liked your post',
  comment_like:          'liked your comment',
  post_reaction:         'reacted to your post',
  comment_reaction:      'reacted to your comment',
  post_comment:          'commented on your post',
  post_repost:           'reposted your post',
  post_mention:          'mentioned you in a post',
  comment_reply:         'replied to your comment',
  user_post:             'made a new post',
  wall_post:             'posted on your wall',
  wall_post_pending:     'wants to post on your wall',
  wall_post_approved:    'approved your wall post',
  group_join_request:    'wants to join your group',
  group_join_approved:   'approved your request to join a group',
  group_join_rejected:   'declined your request to join a group',
  group_invite_accepted: 'added you to a group',
  new_report:            'submitted a new report — tap to review',
  waitlist_join:         'joined the waitlist — tap to review',
  page_post:             'published a new post on a page you follow',
  group_tag:             'tagged your group in a post',
  page_member_invite:    'invited you to join a page as a team member',
  fediverse_post:        'posted something new on the fediverse',
  atproto_post:          'posted something new on Bluesky',
  fediverse_follow:      'followed you from the fediverse',
  atproto_follow:        'followed you on Bluesky',
  // AGORA-469: the new account's handle follows, from the notification's data.
  account_moved:         'moved to',
}

function notifTarget(n: any): string | null {
  switch (n.type) {
    case 'friend_request':
    case 'friend_accepted':
    // AGORA-313: a follow has no post to land on, so it routes to the
    // follower. Remote stubs carry the synthetic handle@domain username
    // upsertRemoteAPUser/getOrCreateRemoteATUser build, which /profile
    // already resolves.
    case 'fediverse_follow':
    case 'atproto_follow':
    // AGORA-469: the old account's profile says where it went and links there.
    case 'account_moved':
      return n.actor_username ? `/profile/${n.actor_username}` : null
    // AGORA-460: a notification about a comment opens the post at that comment.
    case 'comment_like':
    case 'comment_reaction':
    case 'post_comment':
    case 'comment_reply':
      if (!n.post_id) return null
      return n.comment_id ? `/post/${n.post_id}?comment=${n.comment_id}` : `/post/${n.post_id}`
    case 'post_like':
    case 'post_reaction':
    case 'post_repost':
    case 'post_mention':
    case 'user_post':
    case 'wall_post':
    case 'wall_post_pending':
    case 'wall_post_approved':
      return n.post_id ? `/post/${n.post_id}` : null
    case 'group_join_request':
    case 'group_join_approved':
    case 'group_join_rejected':
    case 'group_invite_accepted':
      return n.data ? `/groups/${n.data}` : '/groups'
    case 'group_tag':
      return n.post_id ? `/post/${n.post_id}` : null
    case 'page_post':
    case 'fediverse_post':
    case 'atproto_post':
      return n.post_id ? `/post/${n.post_id}` : null
    case 'page_member_invite':
      return n.data ? `/pages/${n.data}/settings` : '/pages'
    case 'new_report':
      return '/admin?tab=reports'
    case 'waitlist_join':
      return '/admin?tab=waitlist'
    case 'federation_request':
      return '/admin?tab=federation'
    case 'custom_domain_live':
    case 'custom_domain_verified':
    case 'custom_domain_failed':
    case 'custom_domain_lost':
    case 'custom_domain_rejected':
      return '/settings?tab=bluesky'
    default:
      return null
  }
}

// AGORA-269: renders each actor's name through renderName so a Fediverse
// display name's :shortcode: (already serialized onto each actor as
// `emojis` by the backend) shows as its inline image here too, same as the
// feed/comments/search already do — this page just never called it.
function groupedActorText(actors: any[], count: number): React.ReactNode {
  const names = actors.map(a => renderName(a.display_name || a.username || 'Someone', a.emojis))
  // Use names.length (distinct actors) for interpolation — count may exceed
  // names.length when the same actor acted multiple times (AGORA-135).
  if (names.length === 0) return 'Someone'
  if (names.length === 1) return names[0]
  if (names.length === 2) return <>{names[0]} and {names[1]}</>
  // 3+ distinct actors shown; remaining folded into "X others"
  const others = count - 2
  if (others <= 0) return <>{names[0]}, {names[1]}, and {names[2]}</>
  return <>{names[0]}, {names[1]}, and {others} other{others !== 1 ? 's' : ''}</>
}

export default function NotificationsPage() {
  const qc = useQueryClient()
  const [localState, setLocalState] = useState<Record<string, 'accepted' | 'declined'>>({})
  const [listModalFriend, setListModalFriend] = useState<any | null>(null)

  const { data, isLoading } = useQuery({
    queryKey: ['notifications'],
    queryFn: () => notificationsApi.list().then(r => r.data),
  })

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['notifications'] })
    qc.invalidateQueries({ queryKey: ['unread-count'] })
  }

  const markAll  = useMutation({ mutationFn: () => notificationsApi.markAllRead(), onSuccess: invalidate })
  const markRead = useMutation({
    mutationFn: (n: any) => n.grouped
      ? notificationsApi.markManyRead(n.ids)
      : notificationsApi.markRead(n.id),
    onSuccess: invalidate,
  })
  const accept   = useMutation({
    mutationFn: ({ actorId }: { actorId: string; actor: any; notif: any }) => friendsApi.acceptRequest(actorId),
    onSuccess: (_, { actor, notif }) => {
      qc.invalidateQueries({ queryKey: ['friends'] })
      invalidate()
      if (actor) setListModalFriend(actor)
      markRead.mutate(notif)
    },
  })
  const decline  = useMutation({ mutationFn: (id: string) => friendsApi.declineRequest(id), onSuccess: invalidate })

  const notifs   = data?.notifications || []
  const hasUnread = notifs.some((n: any) => !n.read)

  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between">
        <h1 className="text-xl font-bold">Notifications</h1>
        {hasUnread && (
          <button onClick={() => markAll.mutate()} className="btn-ghost text-sm">Mark all read</button>
        )}
      </div>

      {listModalFriend && (
        <FriendListModal
          friend={listModalFriend}
          onClose={() => setListModalFriend(null)}
        />
      )}

      {isLoading && <div className="text-center py-8 text-agora-400">Loading…</div>}
      {notifs.length === 0 && !isLoading && (
        <div className="card p-12 text-center text-agora-400">
          <Bell size={32} className="mx-auto mb-2" /><p>No notifications yet.</p>
        </div>
      )}

      <div className="space-y-1">
        {notifs.map((n: any) => {
          const target      = notifTarget(n)
          const isFriendReq = n.type === 'friend_request'
          const localAction = localState[n.id]

          return (
            <div key={n.id} className={`card p-3 space-y-2 ${!n.read ? 'border-l-2 border-l-agora-600' : ''}`}>

              {/* Main row — entire thing is a link except friend_request which has buttons */}
              {target && !isFriendReq ? (
                <Link
                  to={target}
                  onClick={() => { if (!n.read) markRead.mutate(n) }}
                  className="flex items-start gap-3 hover:opacity-80 transition-opacity"
                >
                  <NotifAvatar n={n} />
                  <NotifBody n={n} />
                  {!n.read && <div className="w-2 h-2 rounded-full bg-agora-600 flex-shrink-0 mt-1.5" />}
                </Link>
              ) : (
                <div className="flex items-start gap-3">
                  <NotifAvatar n={n} />
                  <NotifBody n={n} />
                  {!n.read && <div className="w-2 h-2 rounded-full bg-agora-600 flex-shrink-0 mt-1.5" />}
                </div>
              )}

              {/* Friend request actions */}
              {isFriendReq && n.actor_id && (
                <div className="pl-12 flex gap-2 flex-wrap">
                  {(localAction === 'accepted' || n.friend_status === 'accepted') ? (
                    <span className="text-xs text-green-600 font-medium flex items-center gap-1">
                      <UserCheck size={13} /> You are now friends
                    </span>
                  ) : (localAction === 'declined' || n.friend_status === 'declined') ? (
                    <span className="text-xs text-agora-400">Request declined</span>
                  ) : (
                    <>
                      <button
                        onClick={() => {
                          setLocalState(s => ({ ...s, [n.id]: 'accepted' }))
                          accept.mutate({ actorId: n.actor_id, actor: { id: n.actor_id, username: n.actor_username, display_name: n.actor_display_name, avatar_url: n.actor_avatar_url }, notif: n })
                        }}
                        className="btn-primary text-xs py-1 px-3 flex items-center gap-1"
                      >
                        <UserCheck size={13} /> Accept
                      </button>
                      <button
                        onClick={() => { setLocalState(s => ({ ...s, [n.id]: 'declined' })); decline.mutate(n.actor_id); markRead.mutate(n) }}
                        className="btn-secondary text-xs py-1 px-3 flex items-center gap-1"
                      >
                        <UserX size={13} /> Decline
                      </button>
                      <Link
                        to={`/profile/${n.actor_username}`}
                        onClick={() => { if (!n.read) markRead.mutate(n) }}
                        className="btn-ghost text-xs py-1 px-2 text-agora-500"
                      >
                        View profile
                      </Link>
                    </>
                  )}
                </div>
              )}
            </div>
          )
        })}
      </div>
    </div>
  )
}

function NotifAvatar({ n }: { n: any }) {
  const avatarUrl = n.grouped ? n.actors?.[0]?.avatar_url : n.actor_avatar_url
  return (
    <div className="w-9 h-9 rounded-full bg-agora-100 dark:bg-agora-700 flex items-center justify-center flex-shrink-0 overflow-hidden">
      {avatarUrl
        ? <img src={avatarUrl} alt="" className="w-full h-full object-cover" />
        : (typeIcon[n.type] || <Bell size={16} />)
      }
    </div>
  )
}

function NotifBody({ n }: { n: any }) {
  const system = systemNotifText[n.type]
  if (system) {
    return (
      <div className="flex-1 min-w-0">
        <p className="text-sm">{system(n.data || 'your custom domain')}</p>
        <p className="text-xs text-agora-400 mt-0.5">
          {formatDistanceToNow(new Date(n.created_at), { addSuffix: true })}
        </p>
      </div>
    )
  }
  const reactionEmoji = (n.type === 'post_reaction' || n.type === 'comment_reaction') && n.data
    ? ` ${REACTION_MAP[n.data]?.emoji || ''}` : ''
  const actorText = n.grouped
    ? groupedActorText(n.actors ?? [], n.count ?? 1)
    : renderName(n.actor_display_name || n.actor_username, n.actor_emojis)
  return (
    <div className="flex-1 min-w-0">
      <p className="text-sm">
        <span className="font-semibold">{actorText}</span>
        {' '}{notifText[n.type] || ''}{reactionEmoji}{n.type === 'account_moved' && n.data ? ` ${n.data}` : ''}
      </p>
      <p className="text-xs text-agora-400 mt-0.5">
        {formatDistanceToNow(new Date(n.created_at), { addSuffix: true })}
      </p>
    </div>
  )
}
