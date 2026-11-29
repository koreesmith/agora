import { useState, useEffect, useRef } from 'react'
import { useParams, Link } from 'react-router-dom'
import { useQuery, useMutation, useQueryClient, useInfiniteQuery } from '@tanstack/react-query'
import { usersApi, feedApi, friendsApi, albumsApi, dmApi, blocksApi, federationApi, atprotoApi } from '../api'
import { useAuthStore } from '../store/auth'
import { useChatStore } from '../store/chat'
import PostCard from '../components/feed/PostCard'
import { renderContent, renderName } from '../components/feed/CommentsSection'
import { handle } from '../utils/handle'
import { UserPlus, UserCheck, UserX, Clock, Lock, FileText, Images, Globe, Users, X, Bell, BellOff, PenLine, CheckCircle, XCircle, MessageCircle, ShieldOff, Shield, RefreshCw, Flag, ArrowRightCircle } from 'lucide-react'
import FriendListModal from '../components/common/FriendListModal'
import ReportModal from '../components/feed/ReportModal'
import CustomHandle from '../components/common/CustomHandle'
import LockedBadge from '../components/common/LockedBadge'

const visIcon: Record<string, React.ReactNode> = {
  public:  <Globe size={10} />,
  friends: <Users size={10} />,
  private: <Lock  size={10} />,
}

export default function ProfilePage() {
  const { username } = useParams<{ username: string }>()
  const { user: me } = useAuthStore()
  const { openChat } = useChatStore()
  const qc = useQueryClient()
  const [tab, setTab] = useState<'posts'|'photos'|'wall'>('posts')
  const [lightbox, setLightbox] = useState<string | null>(null)
  const [showWallComposer, setShowWallComposer] = useState(false)
  const [showReport, setShowReport] = useState(false)
  const [wallContent, setWallContent] = useState('')
  const [wallPosting, setWallPosting] = useState(false)

  const { data: profile, isLoading } = useQuery({
    queryKey: ['profile', username],
    queryFn: () => usersApi.getProfile(username!).then(r => r.data),
  })

  const isSelf = me?.id === profile?.id || me?.username === username
  const canSeeTimeline = isSelf || (!profile?.hide_timeline && (!profile?.profile_private || profile?.friend_status === 'accepted'))

  // AGORA-424: the posts tab loads a page at a time and fetches the next one
  // as the sentinel below the list scrolls into view, like the main feed.
  const POSTS_PAGE_SIZE = 20
  const postsBottomRef = useRef<HTMLDivElement>(null)
  const {
    data: postsData,
    fetchNextPage: fetchMorePosts,
    hasNextPage: hasMorePosts,
    isFetchingNextPage: loadingMorePosts,
    isFetchNextPageError: morePostsFailed,
  } = useInfiniteQuery({
    queryKey: ['user-posts', username],
    queryFn: ({ pageParam = 0 }) =>
      feedApi.getUserPosts(username!, { offset: pageParam, limit: POSTS_PAGE_SIZE }).then(r => r.data),
    getNextPageParam: (last, pages) => last.posts?.length === POSTS_PAGE_SIZE ? pages.length * POSTS_PAGE_SIZE : undefined,
    initialPageParam: 0,
    enabled: !!profile && canSeeTimeline && tab === 'posts',
  })

  // A failed page stops auto-loading (otherwise the sentinel, still in view,
  // would retry in a tight loop); the Retry button below drives it instead.
  useEffect(() => {
    const el = postsBottomRef.current
    if (!el || !hasMorePosts || loadingMorePosts || morePostsFailed) return
    const obs = new IntersectionObserver(entries => {
      if (entries[0].isIntersecting) fetchMorePosts()
    }, { rootMargin: '400px' })
    obs.observe(el)
    return () => obs.disconnect()
  }, [hasMorePosts, loadingMorePosts, morePostsFailed, fetchMorePosts, tab, postsData])

  // Photos/Wall require auth — the tabs are hidden for guests, but also
  // gate the queries so a stale tab state can't fire an unauthenticated request.
  const { data: albumsData } = useQuery({
    queryKey: ['user-albums', username],
    queryFn: () => albumsApi.listForUser(username!).then(r => r.data),
    enabled: !!profile && canSeeTimeline && tab === 'photos' && !!me,
  })

  const { data: wallData, refetch: refetchWall } = useQuery({
    queryKey: ['wall', username],
    queryFn: () => feedApi.getWall(username!).then(r => r.data),
    enabled: !!profile && tab === 'wall' && !!me,
  })

  const { data: wallQueueData, refetch: refetchQueue } = useQuery({
    queryKey: ['wall-queue'],
    queryFn: () => feedApi.getWallQueue().then(r => r.data),
    enabled: !!profile && tab === 'wall' && profile.friend_status === 'self' && !!me,
  })

  const [listModalFriend, setListModalFriend] = useState<any | null>(null)

  const inv = () => {
    qc.invalidateQueries({ queryKey: ['profile', username] })
    qc.invalidateQueries({ queryKey: ['friends'] })
    qc.invalidateQueries({ queryKey: ['requests'] })
    qc.invalidateQueries({ queryKey: ['notifications'] })
  }

  // AGORA-381: pull a remote account's profile, avatar and cover again now,
  // for when they look out of date, instead of waiting for the hourly sync.
  const refreshRemote = useMutation({
    mutationFn: () => usersApi.refreshRemoteProfile(username!),
    onSuccess: inv,
  })

  const sendReq = useMutation({
    mutationFn: () => friendsApi.sendRequest(profile.id),
    onSuccess: () => { inv(); setListModalFriend(profile) },
  })
  const accept  = useMutation({
    mutationFn: () => friendsApi.acceptRequest(profile.id),
    onSuccess: () => { inv(); setListModalFriend(profile) },
  })
  const decline = useMutation({ mutationFn: () => friendsApi.declineRequest(profile.id), onSuccess: inv })
  const unfriend= useMutation({ mutationFn: () => friendsApi.unfriend(profile.id), onSuccess: inv })
  const toggleNotify = useMutation({
    mutationFn: () => profile.post_notifications_enabled
      ? usersApi.disablePostNotify(profile.username)
      : usersApi.enablePostNotify(profile.username),
    onSuccess: inv,
  })

  // AGORA-167: fediverse accounts have no friending concept — follow/notify
  // (ap_following) is the equivalent, surfaced here instead of Add friend.
  // AGORA-307: flip the button to "Requested"/"Following" on click instead of
  // waiting on the round trip (actor resolution + queue drain) to finish, and
  // roll back if the request actually fails.
  const followFed = useMutation({
    mutationFn: () => federationApi.followFediverseAccount(profile.ap_actor_url),
    onMutate: async () => {
      await qc.cancelQueries({ queryKey: ['profile', username] })
      const previous = qc.getQueryData(['profile', username])
      // Only a locked account leaves the follow waiting on approval; any
      // other is followed outright, so don't flash "Requested" for it.
      qc.setQueryData(['profile', username], (old: any) => old && (old.manually_approves_followers
        ? { ...old, follow_pending: true }
        : { ...old, following: true, follow_pending: false }))
      return { previous }
    },
    onError: (_err, _vars, ctx) => { if (ctx?.previous) qc.setQueryData(['profile', username], ctx.previous) },
    onSuccess: inv,
  })
  const unfollowFed = useMutation({
    mutationFn: () => federationApi.unfollowFediverseAccount(profile.follow_id),
    onSuccess: inv,
  })
  const toggleFedNotify = useMutation({
    mutationFn: () => federationApi.toggleFollowNotify(profile.follow_id, !profile.follow_notify),
    onSuccess: inv,
  })

  // AGORA-234: native Bluesky accounts have no friending concept either —
  // follow/notify (at_following) is the equivalent, same as the fediverse
  // block above but against the AT Proto endpoints. profile.username is the
  // account's Bluesky handle for these rows (getOrCreateRemoteATUser stores
  // the handle as the username), so it doubles as the "actor" to follow.
  const followBsky = useMutation({
    mutationFn: () => atprotoApi.followBlueskyAccount(profile.username),
    onMutate: async () => {
      await qc.cancelQueries({ queryKey: ['profile', username] })
      const previous = qc.getQueryData(['profile', username])
      qc.setQueryData(['profile', username], (old: any) => old && { ...old, following: true })
      return { previous }
    },
    onError: (_err, _vars, ctx) => { if (ctx?.previous) qc.setQueryData(['profile', username], ctx.previous) },
    onSuccess: inv,
  })
  const unfollowBsky = useMutation({
    mutationFn: () => atprotoApi.unfollowBlueskyAccount(profile.follow_id),
    onSuccess: inv,
  })
  const toggleBskyNotify = useMutation({
    mutationFn: () => atprotoApi.toggleFollowNotify(profile.follow_id, !profile.follow_notify),
    onSuccess: inv,
  })

  const wallApprove = useMutation({
    mutationFn: (id: string) => feedApi.wallApprove(id),
    onSuccess: () => { refetchWall(); refetchQueue() },
  })
  const wallReject = useMutation({
    mutationFn: (id: string) => feedApi.wallReject(id),
    onSuccess: () => { refetchWall(); refetchQueue() },
  })

  const startDM = useMutation({
    mutationFn: () => dmApi.startConversation(profile.username),
    onSuccess: (res) => openChat(res.data.id),
  })

  const toggleBlock = useMutation({
    mutationFn: () => profile.is_blocked
      ? blocksApi.unblock(profile.username)
      : blocksApi.block(profile.username),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['profile', username] })
      qc.invalidateQueries({ queryKey: ['friends'] })
      // AGORA-426: their notifications drop out of the list and the count.
      qc.invalidateQueries({ queryKey: ['notifications'] })
      qc.invalidateQueries({ queryKey: ['unread-count'] })
    },
  })

  const handlePostToWall = async () => {
    if (!wallContent.trim()) return
    setWallPosting(true)
    try {
      await feedApi.createPost({ content: wallContent, wall_user_id: profile.id })
      setWallContent('')
      setShowWallComposer(false)
      refetchWall()
    } finally {
      setWallPosting(false)
    }
  }

  if (isLoading) return <div className="text-center py-12 text-agora-400">Loading…</div>
  if (!profile)  return <div className="text-center py-12 text-agora-400">User not found.</div>

  // AGORA-426: an account the viewer blocked. The server used to answer "not
  // found" for it, which left no way to unblock from here; now it says so, and
  // this is all the profile shows.
  if (me && !isSelf && profile.is_blocked) return (
    <div className="card p-6 text-center space-y-3">
      <div className="w-20 h-20 mx-auto rounded-full bg-agora-200 dark:bg-agora-700 overflow-hidden">
        {profile.avatar_url
          ? <img src={profile.avatar_url} alt="" className="w-full h-full object-cover" />
          : <span className="w-full h-full flex items-center justify-center text-2xl font-bold text-agora-600">{profile.display_name?.[0]?.toUpperCase()}</span>
        }
      </div>
      <div>
        <h1 className="text-xl font-bold">{renderName(profile.display_name, profile.emojis)}</h1>
        <p className="text-agora-500 text-sm">{handle(profile.username, profile.is_remote, profile.remote_instance)}</p>
      </div>
      <p className="text-agora-500 dark:text-agora-400 text-sm">You blocked this account. You won't see its posts or notifications, and it can't see your profile or contact you here.</p>
      <button
        onClick={() => { if (confirm(`Unblock ${profile.display_name}?`)) toggleBlock.mutate() }}
        disabled={toggleBlock.isPending}
        className="btn-secondary text-sm inline-flex items-center gap-1"
      >
        <ShieldOff size={15}/> Unblock
      </button>
    </div>
  )

  const status = profile.friend_status
  const isBluesky = profile.remote_instance === 'bsky.app'
  // AGORA-334: an Agora user on another instance has an ap_actor_url too since
  // AGORA-329, so that field alone no longer tells a fediverse account apart
  // from a peer's user. can_friend is the backend's answer to that question,
  // and it is what decides whether friending is offered at all.
  const canFriend = !!profile.can_friend
  // "Fediverse" here means an account that can only be followed, never
  // friended, which is what the follow-only UI below is for.
  const isFediverse = !!profile.ap_actor_url && !canFriend
  // A remote Agora user gets both: friending, matching the same-instance
  // experience, and following, which is still meaningful on its own.
  const isRemoteAgora = !!profile.ap_actor_url && canFriend
  const canSeeContent = isSelf || (!profile.hide_timeline && (!profile.profile_private || status === 'accepted'))

  // AGORA-306: the account gates follows behind manual approval and this
  // viewer isn't through that gate yet. Fediverse only — AT Proto has no
  // follow-approval mechanism, so a Bluesky account is never locked.
  // `following` means accepted (not merely requested), and a mutual follow
  // clears the lock just as an Accept does: either way there's no gate left
  // standing between the two accounts.
  const showLock = isFediverse && !isSelf
    && !!profile.manually_approves_followers
    && !profile.following && !profile.follows_back

  const albums: any[] = albumsData?.albums ?? []
  // Offset paging can repeat a post when a new one is published mid-scroll,
  // so de-duplicate by id across pages.
  // AGORA-447: the first page also carries the author's pinned posts. They go at
  // the top, marked, and are left out of the list below so none shows twice.
  const pinnedPosts: any[] = postsData?.pages?.[0]?.pinned_posts ?? []
  const pinnedIds = new Set(pinnedPosts.map((p: any) => p.id))
  const posts: any[]  = Array.from(
    new Map((postsData?.pages.flatMap(pg => pg.posts ?? []) ?? []).map((p: any) => [p.id, p])).values()
  ).filter((p: any) => !pinnedIds.has(p.id))

  return (
    <>
    {listModalFriend && (
      <FriendListModal
        friend={listModalFriend}
        onClose={() => setListModalFriend(null)}
      />
    )}
    {showReport && <ReportModal userId={profile.id} onClose={() => setShowReport(false)} />}
    <div className="space-y-4">
      {/* AGORA-471: an account that moved says where, and links there. A friend
          of an Agora account asks the new one from its own profile. */}
      {profile.moved_to_actor_url && (
        <div className="card p-4 border-sky-300 dark:border-sky-700 bg-sky-50 dark:bg-sky-900/20 flex items-start gap-3">
          <ArrowRightCircle size={20} className="text-sky-600 shrink-0 mt-0.5" />
          <div className="text-sm min-w-0">
            <p className="font-semibold">
              {isSelf ? 'You moved this account' : `${profile.display_name || profile.username} has moved`}
            </p>
            <p className="text-agora-600 dark:text-agora-300 break-words">
              {isSelf ? 'It now points to ' : 'Find them at '}
              {profile.moved_to_username
                ? <Link to={`/profile/${profile.moved_to_username}`} className="font-medium text-agora-700 dark:text-agora-200 underline">{profile.moved_to_username}</Link>
                : <a href={profile.moved_to_actor_url} target="_blank" rel="noopener noreferrer" className="font-medium text-agora-700 dark:text-agora-200 underline">{profile.moved_to_handle || profile.moved_to_actor_url}</a>}
              .
            </p>
            {!isSelf && <p className="text-agora-500 text-xs mt-1">Friendships do not move. If you were friends, send a friend request to the new account.</p>}
          </div>
        </div>
      )}
      {/* Cover + avatar */}
      <div className="card overflow-hidden">
        <div className="h-32 bg-gradient-to-r from-agora-300 to-agora-500 dark:from-agora-700 dark:to-agora-900">
          {profile.cover_url && (
            <img
              src={profile.cover_url}
              alt=""
              className="w-full h-full object-cover cursor-zoom-in"
              onClick={() => setLightbox(profile.cover_url)}
            />
          )}
        </div>
        <div className="px-4 pb-4">
          <div className="flex items-end justify-between -mt-10 mb-3">
            {/* AGORA-306: the badge is a sibling of the avatar circle, not a
                child — that circle is overflow-hidden to crop the photo, so
                anything positioned inside it gets clipped away at the edge. */}
            <div className="relative flex-shrink-0">
              <div className="w-20 h-20 rounded-full border-4 border-white dark:border-agora-800 bg-agora-200 dark:bg-agora-700 overflow-hidden">
                {profile.avatar_url
                  ? <img src={profile.avatar_url} alt="" className="w-full h-full object-cover cursor-zoom-in" onClick={() => setLightbox(profile.avatar_url)} />
                  : <span className="w-full h-full flex items-center justify-center text-2xl font-bold text-agora-600">{profile.display_name?.[0]?.toUpperCase()}</span>
                }
              </div>
              <LockedBadge size="md" locked={showLock} pending={profile.follow_pending} />
            </div>
            <div className="flex gap-2 mt-10">
              {!me && !isSelf && (
                <Link to="/login" className="btn-primary text-sm flex items-center gap-1">
                  <UserPlus size={16}/> Sign in to interact
                </Link>
              )}
              {me && !isSelf && isFediverse && (
                <div className="flex gap-2">
                  {/* AGORA-306: three states, not two. A follow of a locked
                      account sits un-Accepted for as long as its owner takes
                      to approve it, and collapsing that into "not following"
                      made the button spring back to "Follow" on click, as
                      though nothing had been sent. Clicking through here
                      withdraws the request, which is the same unfollow call. */}
                  <button
                    onClick={() => {
                      if (profile.following || profile.follow_pending) {
                        const q = profile.follow_pending
                          ? `Withdraw your follow request to ${profile.display_name}?`
                          : `Unfollow ${profile.display_name}?`
                        if (confirm(q)) unfollowFed.mutate()
                      } else followFed.mutate()
                    }}
                    disabled={followFed.isPending || unfollowFed.isPending}
                    title={profile.follow_pending ? 'Waiting for this account to approve your follow request' : undefined}
                    className={profile.following || profile.follow_pending ? 'btn-secondary text-sm flex items-center gap-1' : 'btn-primary text-sm flex items-center gap-1'}
                  >
                    {profile.following  ? <><UserCheck size={16}/> Following</>
                      : profile.follow_pending ? <><Clock size={16}/> Requested</>
                      : <><UserPlus size={16}/> Follow</>}
                  </button>
                  {profile.following && (
                    <button
                      onClick={() => toggleFedNotify.mutate()}
                      disabled={toggleFedNotify.isPending}
                      title={profile.follow_notify ? 'Turn off notifications for this account' : 'Notify me when they post'}
                      className={`btn-secondary text-sm flex items-center gap-1 ${profile.follow_notify ? 'text-agora-700 dark:text-agora-200 border-agora-400' : 'text-agora-400'}`}
                    >
                      {profile.follow_notify ? <><BellOff size={15}/> Notifying</> : <><Bell size={15}/> Notify me</>}
                    </button>
                  )}
                  <button
                    onClick={() => { if (confirm(profile.is_blocked ? `Unblock ${profile.display_name}?` : `Block ${profile.display_name}? They won't be able to see your profile or contact you.`)) toggleBlock.mutate() }}
                    disabled={toggleBlock.isPending}
                    className="btn-secondary text-sm flex items-center gap-1 text-agora-400"
                    title={profile.is_blocked ? 'Unblock' : 'Block'}
                  >
                    {profile.is_blocked ? <ShieldOff size={15}/> : <Shield size={15}/>}
                    {profile.is_blocked ? 'Unblock' : 'Block'}
                  </button>
                </div>
              )}
              {me && !isSelf && isBluesky && (
                <div className="flex gap-2">
                  <button
                    onClick={() => { if (profile.following) { if (confirm(`Unfollow ${profile.display_name}?`)) unfollowBsky.mutate() } else followBsky.mutate() }}
                    disabled={followBsky.isPending || unfollowBsky.isPending}
                    className={profile.following ? 'btn-secondary text-sm flex items-center gap-1' : 'btn-primary text-sm flex items-center gap-1'}
                  >
                    {profile.following ? <><UserCheck size={16}/> Following</> : <><UserPlus size={16}/> Follow</>}
                  </button>
                  {profile.following && (
                    <button
                      onClick={() => toggleBskyNotify.mutate()}
                      disabled={toggleBskyNotify.isPending}
                      title={profile.follow_notify ? 'Turn off notifications for this account' : 'Notify me when they post'}
                      className={`btn-secondary text-sm flex items-center gap-1 ${profile.follow_notify ? 'text-agora-700 dark:text-agora-200 border-agora-400' : 'text-agora-400'}`}
                    >
                      {profile.follow_notify ? <><BellOff size={15}/> Notifying</> : <><Bell size={15}/> Notify me</>}
                    </button>
                  )}
                  <button
                    onClick={() => { if (confirm(profile.is_blocked ? `Unblock ${profile.display_name}?` : `Block ${profile.display_name}? They won't be able to see your profile or contact you.`)) toggleBlock.mutate() }}
                    disabled={toggleBlock.isPending}
                    className="btn-secondary text-sm flex items-center gap-1 text-agora-400"
                    title={profile.is_blocked ? 'Unblock' : 'Block'}
                  >
                    {profile.is_blocked ? <ShieldOff size={15}/> : <Shield size={15}/>}
                    {profile.is_blocked ? 'Unblock' : 'Block'}
                  </button>
                </div>
              )}
              {/* AGORA-334: a remote Agora user gets the same Add friend
                  affordance as somebody on this instance, plus Follow, which
                  is still a meaningful thing to do on its own. Before this the
                  ap_actor_url check swallowed them into the follow-only UI and
                  there was no way to friend across instances from a profile at
                  all. */}
              {me && !isSelf && isRemoteAgora && !status && (
                <div className="flex gap-2">
                  <button onClick={() => sendReq.mutate()} className="btn-primary text-sm flex items-center gap-1">
                    <UserPlus size={16}/> Add friend
                  </button>
                  <button
                    onClick={() => {
                      if (profile.following || profile.follow_pending) {
                        if (confirm(`Unfollow ${profile.display_name}?`)) unfollowFed.mutate()
                      } else followFed.mutate()
                    }}
                    disabled={followFed.isPending || unfollowFed.isPending}
                    className="btn-secondary text-sm flex items-center gap-1"
                  >
                    {profile.following ? <><UserCheck size={16}/> Following</>
                      : profile.follow_pending ? <><Clock size={16}/> Requested</>
                      : <><UserPlus size={16}/> Follow</>}
                  </button>
                  <button
                    onClick={() => { if (confirm(profile.is_blocked ? `Unblock ${profile.display_name}?` : `Block ${profile.display_name}? They won't be able to see your profile or contact you.`)) toggleBlock.mutate() }}
                    disabled={toggleBlock.isPending}
                    className="btn-secondary text-sm flex items-center gap-1 text-agora-400"
                    title={profile.is_blocked ? 'Unblock' : 'Block'}
                  >
                    {profile.is_blocked ? <ShieldOff size={15}/> : <Shield size={15}/>}
                    {profile.is_blocked ? 'Unblock' : 'Block'}
                  </button>
                </div>
              )}
              {me && !isSelf && !isFediverse && !isRemoteAgora && !isBluesky && !status && (
                <div className="flex gap-2">
                  <button onClick={() => sendReq.mutate()} className="btn-primary text-sm flex items-center gap-1">
                    <UserPlus size={16}/> Add friend
                  </button>
                  <button
                    onClick={() => { if (confirm(profile.is_blocked ? `Unblock ${profile.display_name}?` : `Block ${profile.display_name}? They won't be able to see your profile or contact you.`)) toggleBlock.mutate() }}
                    disabled={toggleBlock.isPending}
                    className="btn-secondary text-sm flex items-center gap-1 text-agora-400"
                    title={profile.is_blocked ? 'Unblock' : 'Block'}
                  >
                    {profile.is_blocked ? <ShieldOff size={15}/> : <Shield size={15}/>}
                    {profile.is_blocked ? 'Unblock' : 'Block'}
                  </button>
                </div>
              )}
              {!isSelf && status === 'pending' && (
                <button disabled className="btn-secondary text-sm flex items-center gap-1"><Clock size={16}/> Pending</button>
              )}
              {!isSelf && status === 'pending_incoming' && (
                <div className="flex gap-2">
                  <button onClick={() => accept.mutate()} className="btn-primary text-sm flex items-center gap-1">
                    <UserCheck size={16}/> Accept request
                  </button>
                  <button onClick={() => { if(confirm('Decline request?')) decline.mutate() }} className="btn-secondary text-sm flex items-center gap-1">
                    <UserX size={16}/> Decline
                  </button>
                </div>
              )}
              {!isSelf && status === 'accepted' && (
                <div className="flex gap-2 flex-wrap">
                  <button onClick={() => { if(confirm('Unfriend?')) unfriend.mutate() }} className="btn-secondary text-sm flex items-center gap-1">
                    <UserCheck size={16}/> Friends
                  </button>
                  <button
                    onClick={() => startDM.mutate()}
                    disabled={startDM.isPending}
                    className="btn-secondary text-sm flex items-center gap-1"
                  >
                    <MessageCircle size={15}/> Message
                  </button>
                  <button
                    onClick={() => toggleNotify.mutate()}
                    disabled={toggleNotify.isPending}
                    title={profile.post_notifications_enabled ? 'Turn off post notifications' : 'Notify me when they post'}
                    className={`btn-secondary text-sm flex items-center gap-1 ${profile.post_notifications_enabled ? 'text-agora-700 dark:text-agora-200 border-agora-400' : 'text-agora-400'}`}
                  >
                    {profile.post_notifications_enabled
                      ? <><BellOff size={15}/> Notifying</>
                      : <><Bell size={15}/> Notify me</>
                    }
                  </button>
                  <button
                    onClick={() => { setTab('wall'); setShowWallComposer(true) }}
                    className="btn-primary text-sm flex items-center gap-1"
                  >
                    <PenLine size={15}/> Write on wall
                  </button>
                  <button
                    onClick={() => { if (confirm(`Block ${profile.display_name}? This will also unfriend them.`)) toggleBlock.mutate() }}
                    disabled={toggleBlock.isPending}
                    className="btn-secondary text-sm flex items-center gap-1 text-red-400"
                    title="Block"
                  >
                    <Shield size={15}/> Block
                  </button>
                </div>
              )}
            </div>
          </div>
          <h1 className="text-xl font-bold">
            {renderName(profile.display_name, profile.emojis)}
            {profile.pronouns && (
              <span className="text-agora-400 dark:text-agora-500 text-base font-normal ml-2">({profile.pronouns})</span>
            )}
          </h1>
          <div className="flex items-center gap-2 flex-wrap">
            <p className="text-agora-500 text-sm">{handle(profile.username, profile.is_remote, profile.remote_instance)}</p>
            {me && !isSelf && profile.is_remote && !isBluesky && (
              <button
                onClick={() => refreshRemote.mutate()}
                disabled={refreshRemote.isPending}
                title="Refresh this profile from its server"
                aria-label="Refresh this profile from its server"
                className="text-agora-400 hover:text-agora-600 dark:hover:text-agora-300 disabled:opacity-50"
              >
                <RefreshCw size={14} className={refreshRemote.isPending ? 'animate-spin' : ''} />
              </button>
            )}
            {refreshRemote.isError && (
              <span className="text-xs text-red-500">Couldn't reach their server</span>
            )}
            {/* AGORA-288: the profile is where identity lives, so a verified
                custom domain gets full size here rather than the compact
                treatment it gets in feeds and search results. */}
            <CustomHandle domain={profile.custom_domain} size="md" />
            {/* AGORA-249: fediverse/Bluesky mutual-follow indicator — meaningful
                regardless of whether the viewer follows them back. */}
            {(isFediverse || isBluesky) && profile.follows_back && (
              <span title="Follows you" className="flex items-center gap-1 text-xs text-agora-600 dark:text-agora-300 bg-agora-100 dark:bg-agora-700 rounded-full px-2 py-0.5">
                <UserCheck size={11} /> Follows you
              </span>
            )}
            {/* AGORA-398: reporting the account itself, not one of its posts.
                Here rather than beside Block because each relationship state
                above draws its own set of buttons, and some have no Block. */}
            {me && !isSelf && (
              <button
                onClick={() => setShowReport(true)}
                title="Report this account"
                className="ml-auto flex items-center gap-1 text-xs text-agora-400 hover:text-red-500 transition-colors"
              >
                <Flag size={12} /> Report
              </button>
            )}
          </div>
          {profile.bio && <p className="text-sm mt-2 text-agora-700 dark:text-agora-300 whitespace-pre-wrap break-words">{renderContent(profile.bio, undefined, profile.emojis)}</p>}
          <div className="flex items-center gap-4 mt-3 text-sm text-agora-500">
            {/* AGORA-253: a remote account's own post/follower/following
                counts, same layout Bluesky itself shows on a profile — in
                place of "friends", which Agora has no concept of for an
                account it doesn't actually track the social graph of. */}
            {(isFediverse || isBluesky) && profile.remote_follower_count != null ? (
              <>
                <span><strong className="text-agora-800 dark:text-agora-200">{profile.remote_post_count ?? 0}</strong> posts</span>
                <span><strong className="text-agora-800 dark:text-agora-200">{profile.remote_follower_count ?? 0}</strong> followers</span>
                <span><strong className="text-agora-800 dark:text-agora-200">{profile.remote_following_count ?? 0}</strong> following</span>
              </>
            ) : (
              <>
                <span><strong className="text-agora-800 dark:text-agora-200">{profile.friend_count || 0}</strong> friends</span>
                {/* AGORA-422: totals across Agora, the Fediverse and Bluesky */}
                {profile.follower_count != null && (
                  <span><strong className="text-agora-800 dark:text-agora-200">{profile.follower_count}</strong> followers</span>
                )}
                {profile.following_count != null && (
                  <span><strong className="text-agora-800 dark:text-agora-200">{profile.following_count}</strong> following</span>
                )}
              </>
            )}
            {profile.location && <span>{profile.location}</span>}
            {profile.website && <a href={profile.website} className="text-agora-600 hover:underline" target="_blank" rel="noreferrer">{profile.website}</a>}
          </div>
        </div>

        {/* Tabs — Photos/Wall require auth, so guests only get Posts */}
        {canSeeContent && (
          <div className="flex border-t border-agora-100 dark:border-agora-700">
            <button onClick={() => setTab('posts')}
              className={`flex-1 flex items-center justify-center gap-1.5 py-2.5 text-sm font-medium transition-colors ${tab === 'posts' ? 'border-b-2 border-agora-600 text-agora-600' : 'text-agora-400 hover:text-agora-600'}`}>
              <FileText size={14} /> Posts
            </button>
            {me && (
              <button onClick={() => setTab('photos')}
                className={`flex-1 flex items-center justify-center gap-1.5 py-2.5 text-sm font-medium transition-colors ${tab === 'photos' ? 'border-b-2 border-agora-600 text-agora-600' : 'text-agora-400 hover:text-agora-600'}`}>
                <Images size={14} /> Photos
              </button>
            )}
            {me && (
              <button onClick={() => setTab('wall')}
                className={`flex-1 flex items-center justify-center gap-1.5 py-2.5 text-sm font-medium transition-colors ${tab === 'wall' ? 'border-b-2 border-agora-600 text-agora-600' : 'text-agora-400 hover:text-agora-600'}`}>
                <PenLine size={14} /> Wall
              </button>
            )}
          </div>
        )}
      </div>

      {/* Private profile gate */}
      {!canSeeContent ? (
        <div className="card p-8 text-center text-agora-400">
          <Lock size={32} className="mx-auto mb-2" />
          {profile.hide_timeline
            ? <>
                <p className="font-medium">Timeline hidden</p>
                <p className="text-sm mt-1">{profile.display_name} has hidden their post timeline.</p>
              </>
            : <>
                <p className="font-medium">This profile is private</p>
                <p className="text-sm mt-1">Add {profile.display_name} as a friend to see their posts.</p>
              </>
          }
        </div>
      ) : tab === 'posts' ? (
        <div className="space-y-4">
          {pinnedPosts.map((p: any) => <PostCard key={`pinned-${p.id}`} post={p} invalidateKey={`user-posts`} showPinned />)}
          {posts.map((p: any) => <PostCard key={p.id} post={p} invalidateKey={`user-posts`} />)}
          {posts.length === 0 && pinnedPosts.length === 0 && <div className="card p-6 text-center text-agora-400 text-sm">No posts yet.</div>}
          <div ref={postsBottomRef} className="h-4" />
          {loadingMorePosts && <div className="text-center text-agora-400 text-sm py-2">Loading more…</div>}
          {morePostsFailed && !loadingMorePosts && (
            <div className="text-center text-sm py-2">
              <p className="text-red-500">Could not load more posts.</p>
              <button onClick={() => fetchMorePosts()} className="btn-secondary text-xs mt-2">Retry</button>
            </div>
          )}
        </div>
      ) : tab === 'wall' ? (
        <div className="space-y-4">
          {/* Wall composer */}
          {!isSelf && status === 'accepted' && showWallComposer && (
            <div className="card p-4 space-y-3">
              <p className="text-sm font-medium text-agora-700 dark:text-agora-300">Write on {profile.display_name}'s wall</p>
              <textarea
                className="input w-full resize-none text-sm"
                rows={3}
                autoComplete="off"
                placeholder={`Write something on ${profile.display_name}'s wall…`}
                value={wallContent}
                onChange={e => setWallContent(e.target.value)}
                autoFocus
              />
              <div className="flex gap-2 justify-end">
                <button onClick={() => { setShowWallComposer(false); setWallContent('') }} className="btn-secondary text-sm">Cancel</button>
                <button onClick={handlePostToWall} disabled={!wallContent.trim() || wallPosting} className="btn-primary text-sm">
                  {wallPosting ? 'Posting…' : 'Post to wall'}
                </button>
              </div>
            </div>
          )}

          {/* Pending queue — wall owner only */}
          {isSelf && (wallQueueData?.posts || []).length > 0 && (
            <div className="card p-4 space-y-3">
              <h3 className="font-semibold text-sm text-agora-700 dark:text-agora-300 flex items-center gap-2">
                <Clock size={15} /> Pending approval ({wallQueueData.posts.length})
              </h3>
              {wallQueueData.posts.map((p: any) => (
                <div key={p.id} className="border border-agora-200 dark:border-agora-600 rounded-xl p-3 space-y-2">
                  <div className="flex items-center gap-2">
                    <Link to={`/profile/${p.author_username}`} className="w-7 h-7 rounded-full bg-agora-200 dark:bg-agora-700 overflow-hidden flex-shrink-0 block">
                      {p.author_avatar_url
                        ? <img src={p.author_avatar_url} alt="" className="w-full h-full object-cover" />
                        : <span className="w-full h-full flex items-center justify-center text-xs font-bold text-agora-600">{p.author_display_name?.[0]}</span>}
                    </Link>
                    <div>
                      <Link to={`/profile/${p.author_username}`} className="text-sm font-medium hover:underline">{p.author_display_name ? renderName(p.author_display_name, p.author_emojis) : p.author_username}</Link>
                      <span className="text-xs text-agora-400 ml-1">@{p.author_username}</span>
                    </div>
                  </div>
                  <p className="text-sm text-agora-700 dark:text-agora-300 whitespace-pre-wrap">{renderContent(p.content, undefined, p.content_emojis)}</p>
                  <div className="flex gap-2">
                    <button onClick={() => wallApprove.mutate(p.id)} className="btn-primary text-xs py-1 px-3 flex items-center gap-1">
                      <CheckCircle size={13} /> Approve
                    </button>
                    <button onClick={() => wallReject.mutate(p.id)} className="btn-secondary text-xs py-1 px-3 flex items-center gap-1 text-red-500">
                      <XCircle size={13} /> Reject
                    </button>
                  </div>
                </div>
              ))}
            </div>
          )}

          {/* Approved wall posts */}
          {(wallData?.posts || []).map((p: any) => (
            <PostCard key={p.id} post={p} invalidateKey="wall" />
          ))}
          {!(wallData?.posts || []).length && (
            <div className="card p-8 text-center text-agora-400 text-sm">
              <PenLine size={28} className="mx-auto mb-2 opacity-40" />
              <p>No wall posts yet.</p>
              {status === 'accepted' && !showWallComposer && (
                <button onClick={() => setShowWallComposer(true)} className="btn-primary text-sm mt-3">
                  Write on {profile.display_name}'s wall
                </button>
              )}
            </div>
          )}
        </div>
      ) : (
        <div className="space-y-3">
          {isSelf && (
            <div className="flex justify-end">
              <Link to="/albums" className="btn-primary text-sm flex items-center gap-1.5">
                <Images size={14} /> Manage albums
              </Link>
            </div>
          )}
          {albums.length === 0 ? (
            <div className="card p-8 text-center text-agora-400 space-y-2">
              <Images size={28} className="mx-auto opacity-40" />
              <p>{isSelf ? "You haven't created any albums yet." : `${profile.display_name} hasn't shared any albums.`}</p>
              {isSelf && <Link to="/albums" className="btn-primary text-sm inline-block mt-1">Create an album</Link>}
            </div>
          ) : (
            <div className="grid grid-cols-2 sm:grid-cols-3 gap-3">
              {albums.map((a: any) => (
                <Link key={a.id} to={`/albums/${a.id}`} className="card overflow-hidden group hover:shadow-md transition-shadow">
                  <div className="aspect-square bg-agora-100 dark:bg-agora-800 overflow-hidden">
                    {a.cover_url
                      ? <img src={a.cover_url} alt="" className="w-full h-full object-cover group-hover:scale-105 transition-transform duration-300" />
                      : <div className="w-full h-full flex items-center justify-center">
                          <Images size={28} className="text-agora-300 dark:text-agora-600" />
                        </div>}
                  </div>
                  <div className="p-2.5">
                    <p className="font-semibold text-sm truncate">{a.title}</p>
                    <div className="flex items-center gap-1 text-xs text-agora-400 mt-0.5">
                      {visIcon[a.visibility]}
                      <span>{a.photo_count} photo{a.photo_count !== 1 ? 's' : ''}</span>
                    </div>
                  </div>
                </Link>
              ))}
            </div>
          )}
        </div>
      )}
    </div>
    {lightbox && (
      <div className="fixed inset-0 z-50 bg-black/90 flex items-center justify-center" onClick={() => setLightbox(null)}>
        <button onClick={() => setLightbox(null)} className="absolute top-4 right-4 bg-black/40 text-white rounded-full p-1.5 hover:bg-black/70">
          <X size={20} />
        </button>
        <img src={lightbox} alt="" className="max-w-[90vw] max-h-[90vh] object-contain rounded-lg shadow-2xl" onClick={e => e.stopPropagation()} />
      </div>
    )}
  </>
  )
}
