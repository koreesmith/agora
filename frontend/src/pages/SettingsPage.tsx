import { useState, useEffect } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link, useSearchParams } from 'react-router-dom'
import { useAuthStore } from '../store/auth'
import { usersApi, authApi, notificationsApi, blocksApi, hiddenPostsApi, keywordMutesApi } from '../api'
import CoverPhoto from '../components/common/CoverPhoto'
import CustomDomainPanel from '../components/common/CustomDomainPanel'
import AccountMigrationPanel from '../components/common/AccountMigrationPanel'

export default function SettingsPage() {
  const { user, updateUser, logout } = useAuthStore()
  const qc = useQueryClient()
  const [searchParams] = useSearchParams()
  const [tab, setTab] = useState<'profile'|'account'|'privacy'|'notifications'|'fediverse'|'bluesky'|'migration'|'data'|'blocked'|'content'>(
    (searchParams.get('tab') as any) || 'profile'
  )

  const [profile, setProfile] = useState({ display_name: user?.display_name||'', pronouns: user?.pronouns||'', bio: user?.bio||'', location: user?.location||'', website: user?.website||'' })
  const [passwords, setPasswords] = useState({ current_password:'', new_password:'' })
  const [emailChange, setEmailChange] = useState({ new_email:'', current_password:'' })
  const [msg, setMsg] = useState('')
  const [err, setErr] = useState('')

  // Fetch fresh profile data from server to populate form with up-to-date values
  const { data: freshProfile } = useQuery({
    queryKey: ['my-profile'],
    queryFn: () => authApi.me().then(r => r.data),
  })
  useEffect(() => {
    if (freshProfile) {
      setProfile({
        display_name: freshProfile.display_name || '',
        pronouns:     freshProfile.pronouns     || '',
        bio:          freshProfile.bio           || '',
        location:     freshProfile.location      || '',
        website:      freshProfile.website       || '',
      })
      // Also sync any fields the store might be missing
      updateUser(freshProfile)
    }
  }, [freshProfile])

  const ok = (m: string) => { setMsg(m); setErr(''); setTimeout(() => setMsg(''), 3000) }
  const fail = (e: any) => setErr(e.response?.data?.error || 'Error')

  const saveProfile = useMutation({
    mutationFn: () => usersApi.updateProfile(profile),
    onSuccess: () => { updateUser(profile); ok('Profile saved') },
    onError: fail,
  })

  const savePassword = useMutation({
    mutationFn: () => authApi.changePassword(passwords),
    onSuccess: () => { setPasswords({ current_password:'', new_password:'' }); ok('Password changed') },
    onError: fail,
  })

  const changeEmail = useMutation({
    mutationFn: () => authApi.requestEmailChange(emailChange),
    onSuccess: () => { setEmailChange({ new_email:'', current_password:'' }); ok('Verification email sent — check your new inbox to confirm the change') },
    onError: fail,
  })

  const togglePrivacy = useMutation({
    mutationFn: () => {
      const newVal = !user?.profile_private
      return usersApi.updateProfile({ profile_private: newVal }).then(() => newVal)
    },
    onSuccess: (newVal) => { updateUser({ profile_private: newVal }); ok('Privacy updated') },
    onError: fail,
  })

  const toggleHideTimeline = useMutation({
    mutationFn: () => {
      const newVal = !(user as any)?.hide_timeline
      return usersApi.updateProfile({ hide_timeline: newVal } as any).then(() => newVal)
    },
    onSuccess: (newVal) => { updateUser({ hide_timeline: newVal } as any); ok('Timeline setting updated') },
    onError: fail,
  })

  const toggleWallApproval = useMutation({
    mutationFn: () => {
      const newVal = !user?.wall_approval_required
      return usersApi.updateProfile({ wall_approval_required: newVal }).then(() => newVal)
    },
    onSuccess: (newVal) => { updateUser({ wall_approval_required: newVal }); ok('Wall setting updated') },
    onError: fail,
  })

  const toggleActivityPub = useMutation({
    mutationFn: () => {
      const newVal = !user?.activitypub_enabled
      return usersApi.updateProfile({ activitypub_enabled: newVal }).then(() => newVal)
    },
    onSuccess: (newVal) => { updateUser({ activitypub_enabled: newVal }); ok('Fediverse setting updated') },
    onError: fail,
  })

  const toggleFediverseNotifications = useMutation({
    mutationFn: () => {
      const newVal = !user?.fediverse_notifications_enabled
      return usersApi.updateProfile({ fediverse_notifications_enabled: newVal }).then(() => newVal)
    },
    onSuccess: (newVal) => { updateUser({ fediverse_notifications_enabled: newVal }); ok('Fediverse notification setting updated') },
    onError: fail,
  })

  const toggleAtproto = useMutation({
    mutationFn: () => {
      const newVal = !user?.atproto_enabled
      return usersApi.updateProfile({ atproto_enabled: newVal }).then(() => newVal)
    },
    onSuccess: (newVal) => { updateUser({ atproto_enabled: newVal }); ok('Bluesky setting updated') },
    onError: fail,
  })

  const toggleAtprotoNotifications = useMutation({
    mutationFn: () => {
      const newVal = !user?.atproto_notifications_enabled
      return usersApi.updateProfile({ atproto_notifications_enabled: newVal }).then(() => newVal)
    },
    onSuccess: (newVal) => { updateUser({ atproto_notifications_enabled: newVal }); ok('Bluesky notification setting updated') },
    onError: fail,
  })

  const uploadAvatar = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const f = e.target.files?.[0]; if (!f) return
    const res = await usersApi.uploadAvatar(f)
    updateUser({ avatar_url: res.data.avatar_url }); ok('Avatar updated')
  }

  const uploadCover = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const f = e.target.files?.[0]; if (!f) return
    try {
      const res = await usersApi.uploadCover(f)
      updateUser({ cover_url: res.data.cover_url }); ok('Cover photo updated')
    } catch (err: any) {
      alert(err?.response?.data?.error || 'Upload failed')
    }
  }

  const saveCoverPosition = async (pos: string) => {
    await usersApi.updateProfile({ cover_position: pos })
    updateUser({ cover_position: pos })
    ok('Cover position saved')
  }

  const exportData = async () => {
    const res = await usersApi.exportData()
    const url = URL.createObjectURL(res.data)
    const a = document.createElement('a'); a.href = url; a.download = 'agora-export.zip'; a.click()
  }

  // AGORA-405: /auth/me reports a pending deletion, so the Data tab can show
  // its date and offer to cancel it.
  const deletionScheduledAt: string | null =
    (freshProfile ? freshProfile.deletion_scheduled_at : user?.deletion_scheduled_at) ?? null
  const setDeletionScheduledAt = (at: string | null) => {
    qc.setQueryData(['my-profile'], (old: any) => old && { ...old, deletion_scheduled_at: at })
    updateUser({ deletion_scheduled_at: at })
  }
  const formatDate = (at: string) => new Date(at).toLocaleDateString(undefined, { dateStyle: 'long' })

  const requestDelete = useMutation({
    mutationFn: () => usersApi.requestDeletion(),
    onSuccess: (res) => {
      const at = res.data.deletion_scheduled_at ?? res.data.scheduled_at
      setDeletionScheduledAt(at)
      ok(`Deletion scheduled for ${formatDate(at)}. You can cancel it until then.`)
    },
    onError: fail,
  })

  const cancelDelete = useMutation({
    mutationFn: () => usersApi.cancelDeletion(),
    onSuccess: () => { setDeletionScheduledAt(null); ok('Account deletion cancelled') },
    onError: fail,
  })

  // ── Notification preferences ────────────────────────────────────────────────
  const { data: emailPrefs } = useQuery({
    queryKey: ['email-prefs'],
    queryFn: () => notificationsApi.getEmailPrefs().then(r => r.data),
    enabled: tab === 'notifications',
  })

  const [emailNotifsEnabled, setEmailNotifsEnabled] = useState(true)
  useEffect(() => {
    if (emailPrefs !== undefined) {
      setEmailNotifsEnabled(emailPrefs.email_notifications_enabled)
    }
  }, [emailPrefs])

  const toggleEmailNotifs = useMutation({
    mutationFn: (enabled: boolean) => notificationsApi.updateEmailPrefs(enabled),
    onSuccess: (_, enabled) => {
      setEmailNotifsEnabled(enabled)
      qc.invalidateQueries({ queryKey: ['email-prefs'] })
      ok(enabled ? 'Email notifications enabled' : 'Email notifications disabled')
    },
    onError: fail,
  })

  // AGORA-309: hidden posts are one of the things the user has chosen not to
  // see; AGORA-457 moved them to the Content tab, away from blocked users.
  const { data: hiddenData, refetch: refetchHidden } = useQuery({
    queryKey: ['hidden-posts'],
    queryFn: () => hiddenPostsApi.list().then(r => r.data),
    enabled: tab === 'content',
  })
  const unhide = useMutation({
    mutationFn: (postId: string) => hiddenPostsApi.unhide(postId),
    onSuccess: () => refetchHidden(),
  })

  const { data: blockedData, refetch: refetchBlocked } = useQuery({
    queryKey: ['blocks'],
    queryFn: () => blocksApi.list().then(r => r.data),
    enabled: tab === 'blocked',
  })

  const unblock = useMutation({
    mutationFn: (username: string) => blocksApi.unblock(username),
    onSuccess: () => refetchBlocked(),
  })

  // AGORA-428: muted keywords sit with hidden posts in the Content tab
  // (AGORA-457): both are things the user has chosen not to see in their timeline.
  const [muteWord, setMuteWord] = useState('')
  const [muteDays, setMuteDays] = useState('0')
  const { data: mutesData, refetch: refetchMutes } = useQuery({
    queryKey: ['keyword-mutes'],
    queryFn: () => keywordMutesApi.list().then(r => r.data),
    enabled: tab === 'content',
  })
  const muteChanged = () => {
    refetchMutes()
    qc.invalidateQueries({ queryKey: ['feed'] })
    qc.invalidateQueries({ queryKey: ['public-feed'] })
  }
  const addMute = useMutation({
    mutationFn: () => keywordMutesApi.add(muteWord.trim(), parseInt(muteDays, 10) || 0),
    onSuccess: () => { setMuteWord(''); muteChanged() },
    onError: fail,
  })
  const removeMute = useMutation({
    mutationFn: (id: string) => keywordMutesApi.remove(id),
    onSuccess: muteChanged,
  })
  const muteRemaining = (expiresAt: string | null) => {
    if (!expiresAt) return 'Forever'
    const ms = new Date(expiresAt).getTime() - Date.now()
    const days = Math.ceil(ms / 86400000)
    if (days >= 2) return `${days} days left`
    const hours = Math.max(1, Math.ceil(ms / 3600000))
    return hours >= 24 ? '1 day left' : `${hours} ${hours === 1 ? 'hour' : 'hours'} left`
  }

  // AGORA-457: 'content' holds what shapes your timeline (muted keywords, hidden
  // posts) and is where further timeline controls belong. Blocked is people only.
  const tabs = ['profile','account','privacy','content','notifications','fediverse','bluesky','migration','data','blocked'] as const

  return (
    <div className="space-y-4">
      <h1 className="text-xl font-bold">Settings</h1>
      {msg && <div className="bg-green-50 dark:bg-green-900/20 border border-green-200 rounded-lg px-3 py-2 text-sm text-green-700 dark:text-green-400">{msg}</div>}
      {err && <div className="bg-red-50 dark:bg-red-900/20 border border-red-200 rounded-lg px-3 py-2 text-sm text-red-700 dark:text-red-400">{err}</div>}

      <div className="flex gap-1 bg-agora-100 dark:bg-agora-800 rounded-lg p-1 flex-wrap">
        {tabs.map(t => (
          <button key={t} onClick={() => setTab(t)}
            className={`flex-1 py-1.5 text-sm font-medium rounded-md transition-colors capitalize ${tab===t ? 'bg-white dark:bg-agora-700 text-agora-900 dark:text-agora-100 shadow-sm' : 'text-agora-500 hover:text-agora-700'}`}>
            {t}
          </button>
        ))}
      </div>

      {tab === 'profile' && (
        <div className="card p-4 space-y-4">
          {/* Cover photo */}
          <div>
            <label className="label mb-1.5">Cover photo</label>
            <div className="rounded-xl overflow-hidden">
              <CoverPhoto
                src={user?.cover_url || ''}
                position={user?.cover_position || '50% 50%'}
                height="h-36"
                editable={true}
                onUpload={uploadCover}
                onPositionSave={saveCoverPosition}
                clickable={false}
              />
            </div>
          </div>

          {/* Avatar */}
          <div className="flex items-center gap-4">
            <div className="w-16 h-16 rounded-full bg-agora-200 dark:bg-agora-700 overflow-hidden flex-shrink-0">
              {user?.avatar_url ? <img src={user.avatar_url} alt="" className="w-full h-full object-cover" />
                : <span className="w-full h-full flex items-center justify-center text-2xl font-bold text-agora-600">{user?.username?.[0]?.toUpperCase()}</span>}
            </div>
            <label className="btn-secondary text-sm cursor-pointer">
              Change avatar
              <input type="file" accept="image/*" className="hidden" onChange={uploadAvatar} />
            </label>
          </div>
          <div><label className="label">Display name</label><input className="input" autoComplete="name" value={profile.display_name} onChange={e=>setProfile(p=>({...p,display_name:e.target.value}))} /></div>
          <div>
            <label className="label">Pronouns</label>
            <input className="input" autoComplete="off" placeholder="e.g. she/her, he/him, they/them" value={profile.pronouns} onChange={e=>setProfile(p=>({...p,pronouns:e.target.value}))} maxLength={50} />
            <p className="text-xs text-agora-400 mt-1">Displayed beside your name on your profile and posts.</p>
          </div>
          <div><label className="label">Bio</label><textarea className="input resize-none" autoComplete="off" rows={3} value={profile.bio} onChange={e=>setProfile(p=>({...p,bio:e.target.value}))} /></div>
          <div><label className="label">Location</label><input className="input" autoComplete="off" value={profile.location} onChange={e=>setProfile(p=>({...p,location:e.target.value}))} /></div>
          <div><label className="label">Website</label><input className="input" type="url" autoComplete="url" value={profile.website} onChange={e=>setProfile(p=>({...p,website:e.target.value}))} /></div>
          <button onClick={() => saveProfile.mutate()} disabled={saveProfile.isPending} className="btn-primary">{saveProfile.isPending?'Saving…':'Save profile'}</button>
        </div>
      )}

      {tab === 'account' && (
        <div className="space-y-4">
        <div className="card p-4 space-y-4">
          <h3 className="font-semibold">Change email address</h3>
          <div>
            <label className="label">Current email</label>
            <input className="input bg-agora-50 dark:bg-agora-800" readOnly value={user?.email || ''} />
          </div>
          <div><label className="label">New email address</label><input type="email" className="input" autoComplete="email" value={emailChange.new_email} onChange={e=>setEmailChange(p=>({...p,new_email:e.target.value}))} /></div>
          <div><label className="label">Current password</label><input type="password" className="input" autoComplete="current-password" value={emailChange.current_password} onChange={e=>setEmailChange(p=>({...p,current_password:e.target.value}))} /></div>
          <p className="text-xs text-agora-400">A verification link will be sent to your new address. Your email won't change until you click the link.</p>
          <button onClick={() => changeEmail.mutate()} disabled={changeEmail.isPending || !emailChange.new_email || !emailChange.current_password} className="btn-primary">{changeEmail.isPending?'Sending…':'Send verification email'}</button>
        </div>
        <div className="card p-4 space-y-4">
          <h3 className="font-semibold">Change password</h3>
          <div><label className="label">Current password</label><input type="password" className="input" autoComplete="current-password" value={passwords.current_password} onChange={e=>setPasswords(p=>({...p,current_password:e.target.value}))} /></div>
          <div><label className="label">New password</label><input type="password" className="input" autoComplete="new-password" value={passwords.new_password} onChange={e=>setPasswords(p=>({...p,new_password:e.target.value}))} /></div>
          <button onClick={() => savePassword.mutate()} disabled={savePassword.isPending} className="btn-primary">{savePassword.isPending?'Saving…':'Change password'}</button>
        </div>
        </div>
      )}

      {tab === 'privacy' && (
        <div className="card p-4 space-y-4">
          <h3 className="font-semibold">Privacy settings</h3>
          <div className="flex items-center justify-between py-2 border-b border-agora-100 dark:border-agora-700">
            <div>
              <p className="font-medium text-sm">Private profile</p>
              <p className="text-xs text-agora-400">Only friends can see your profile page and timeline</p>
            </div>
            <button onClick={() => togglePrivacy.mutate()}
              className={`relative inline-flex h-6 w-11 rounded-full transition-colors flex-shrink-0 ml-4 ${user?.profile_private ? 'bg-agora-700' : 'bg-agora-200 dark:bg-agora-700'}`}>
              <span className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform m-0.5 ${user?.profile_private ? 'translate-x-5' : 'translate-x-0'}`} />
            </button>
          </div>
          <div className="flex items-center justify-between py-2 border-b border-agora-100 dark:border-agora-700">
            <div>
              <p className="font-medium text-sm">Hide timeline from profile</p>
              <p className="text-xs text-agora-400">Nobody can browse your post history on your profile — your posts still appear in friends' feeds normally</p>
            </div>
            <button onClick={() => toggleHideTimeline.mutate()}
              className={`relative inline-flex h-6 w-11 rounded-full transition-colors flex-shrink-0 ml-4 ${(user as any)?.hide_timeline ? 'bg-agora-700' : 'bg-agora-200 dark:bg-agora-700'}`}>
              <span className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform m-0.5 ${(user as any)?.hide_timeline ? 'translate-x-5' : 'translate-x-0'}`} />
            </button>
          </div>
          <div className="flex items-center justify-between py-2">
            <div>
              <p className="font-medium text-sm">Approve wall posts</p>
              <p className="text-xs text-agora-400">Review posts from friends before they appear on your wall</p>
            </div>
            <button onClick={() => toggleWallApproval.mutate()}
              className={`relative inline-flex h-6 w-11 rounded-full transition-colors flex-shrink-0 ml-4 ${user?.wall_approval_required ? 'bg-agora-700' : 'bg-agora-200 dark:bg-agora-700'}`}>
              <span className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform m-0.5 ${user?.wall_approval_required ? 'translate-x-5' : 'translate-x-0'}`} />
            </button>
          </div>
          <div className="flex items-center justify-between py-2 border-b border-agora-100 dark:border-agora-700">
            <div>
              <p className="font-medium text-sm">Who can message you</p>
              <p className="text-xs text-agora-400">Control who can send you direct messages</p>
            </div>
            <select
              className="input text-sm py-1 pl-2 pr-7"
              value={(user as any)?.dm_privacy || 'everyone'}
              onChange={e => usersApi.updateProfile({ dm_privacy: e.target.value }).then(() => updateUser({ dm_privacy: e.target.value } as any))}
            >
              <option value="everyone">Everyone</option>
              <option value="friends">Friends only</option>
              <option value="nobody">Nobody</option>
            </select>
          </div>
        </div>
      )}

      {tab === 'notifications' && (
        <div className="card p-4 space-y-4">
          <h3 className="font-semibold">Notification settings</h3>
          <div className="flex items-center justify-between py-2">
            <div>
              <p className="font-medium text-sm">Email notifications</p>
              <p className="text-xs text-agora-400">Receive emails when someone likes, comments, or sends a friend request. Account emails like verification and password reset are always sent.</p>
            </div>
            <button
              onClick={() => toggleEmailNotifs.mutate(!emailNotifsEnabled)}
              disabled={toggleEmailNotifs.isPending}
              className={`relative inline-flex h-6 w-11 rounded-full transition-colors flex-shrink-0 ml-4 ${emailNotifsEnabled ? 'bg-agora-600' : 'bg-agora-200 dark:bg-agora-700'}`}>
              <span className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform m-0.5 ${emailNotifsEnabled ? 'translate-x-5' : 'translate-x-0'}`} />
            </button>
          </div>
        </div>
      )}

      {/* Fediverse (AGORA-179): the two ActivityPub toggles used to be
          buried at the bottom of Privacy and Notifications respectively,
          with no indication they were related. Follow-a-handle and the
          your-follows list live on the Connections page's Fediverse tab
          instead of here — that's inherently per-account/list-shaped, not
          a settings toggle. */}
      {tab === 'fediverse' && (
        <div className="card p-4 space-y-4">
          <h3 className="font-semibold">Fediverse (ActivityPub)</h3>
          <p className="text-sm text-agora-500">
            Agora can talk to Mastodon and the rest of the Fediverse over ActivityPub — the same open protocol those
            apps use amongst themselves. Turning this on lets people out there follow and see your public posts, and
            reply to them. Private and friends-only posts are never federated either way.
          </p>
          {/* AGORA-365: this used to also gate whether anyone could find and
              friend this account from a directly peered Agora instance, since
              that discovery runs over the same anonymous WebFinger request a
              Mastodon server would use, with no way to tell the two apart.
              Being findable by an instance your own admin chose to peer with
              is a narrower, admin-curated trust decision than "the whole
              fediverse can see me," so it no longer depends on this toggle;
              only your profile's own privacy setting does. */}
          <div className="flex items-center justify-between py-2 border-b border-agora-100 dark:border-agora-700">
            <div>
              <p className="font-medium text-sm">Fediverse (ActivityPub)</p>
              <p className="text-xs text-agora-400">
                Let people on Mastodon and other Fediverse apps follow and see your public posts. Doesn't affect
                being found or friended from an instance federated with this one, only your profile's own privacy
                setting does that.
              </p>
            </div>
            <button onClick={() => toggleActivityPub.mutate()}
              className={`relative inline-flex h-6 w-11 rounded-full transition-colors flex-shrink-0 ml-4 ${user?.activitypub_enabled ? 'bg-agora-700' : 'bg-agora-200 dark:bg-agora-700'}`}>
              <span className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform m-0.5 ${user?.activitypub_enabled ? 'translate-x-5' : 'translate-x-0'}`} />
            </button>
          </div>
          <div className="flex items-center justify-between py-2">
            <div>
              <p className="font-medium text-sm">Fediverse post notifications</p>
              <p className="text-xs text-agora-400">Get notified when a Fediverse account you follow posts something new. Doesn't affect any other notification type.</p>
            </div>
            <button
              onClick={() => toggleFediverseNotifications.mutate()}
              disabled={toggleFediverseNotifications.isPending}
              className={`relative inline-flex h-6 w-11 rounded-full transition-colors flex-shrink-0 ml-4 ${user?.fediverse_notifications_enabled ? 'bg-agora-600' : 'bg-agora-200 dark:bg-agora-700'}`}>
              <span className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform m-0.5 ${user?.fediverse_notifications_enabled ? 'translate-x-5' : 'translate-x-0'}`} />
            </button>
          </div>
          <p className="text-sm text-agora-500 pt-2 border-t border-agora-100 dark:border-agora-700">
            Following a Fediverse handle and managing who you already follow moved to{' '}
            <Link to="/connections?tab=fediverse" className="underline hover:text-agora-700">Connections → Fediverse</Link>.
          </p>
        </div>
      )}

      {/* Bluesky (AGORA-193): independent from the Fediverse toggle above —
          a separate network with its own tradeoffs, not a sub-setting of
          ActivityPub. Follow management lands here once AGORA-195 exists;
          for now this is just the opt-out toggle. */}
      {tab === 'bluesky' && (
        <div className="space-y-4">
        <div className="card p-4 space-y-4">
          <h3 className="font-semibold">Bluesky (AT Protocol)</h3>
          <p className="text-sm text-agora-500">
            Agora can also talk to Bluesky over AT Protocol, a separate network from the Fediverse with its own
            identity and moderation model. Turning this on lets people on Bluesky find, follow, and see your public
            posts. Private and friends-only posts are never federated either way.
          </p>
          <div className="flex items-center justify-between py-2 border-b border-agora-100 dark:border-agora-700">
            <div>
              <p className="font-medium text-sm">Bluesky (AT Protocol)</p>
              <p className="text-xs text-agora-400">Let people on Bluesky find, follow, and see your public posts.</p>
            </div>
            <button onClick={() => toggleAtproto.mutate()}
              className={`relative inline-flex h-6 w-11 rounded-full transition-colors flex-shrink-0 ml-4 ${user?.atproto_enabled ? 'bg-agora-700' : 'bg-agora-200 dark:bg-agora-700'}`}>
              <span className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform m-0.5 ${user?.atproto_enabled ? 'translate-x-5' : 'translate-x-0'}`} />
            </button>
          </div>
          <div className="flex items-center justify-between py-2">
            <div>
              <p className="font-medium text-sm">Bluesky post notifications</p>
              <p className="text-xs text-agora-400">Get notified when a Bluesky account you follow posts something new. Doesn't affect any other notification type.</p>
            </div>
            <button
              onClick={() => toggleAtprotoNotifications.mutate()}
              disabled={toggleAtprotoNotifications.isPending}
              className={`relative inline-flex h-6 w-11 rounded-full transition-colors flex-shrink-0 ml-4 ${user?.atproto_notifications_enabled ? 'bg-agora-600' : 'bg-agora-200 dark:bg-agora-700'}`}>
              <span className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform m-0.5 ${user?.atproto_notifications_enabled ? 'translate-x-5' : 'translate-x-0'}`} />
            </button>
          </div>
          <p className="text-sm text-agora-500 pt-2 border-t border-agora-100 dark:border-agora-700">
            Following a Bluesky handle and managing who you already follow moved to{' '}
            <Link to="/connections?tab=bluesky" className="underline hover:text-agora-700">Connections → Bluesky</Link>.
          </p>
        </div>
        {/* AGORA-284: a custom handle is an AT Proto identity feature, so it
            lives with the rest of the Bluesky settings rather than in a tab
            of its own — but as a separate card, since it's a setup flow with
            its own state, not another toggle. */}
        <CustomDomainPanel />
        </div>
      )}

      {/* AGORA-471: moving to and from this account */}
      {tab === 'migration' && <AccountMigrationPanel />}

      {tab === 'data' && (
        <div className="space-y-4">
          <div className="card p-4 space-y-3">
            <h3 className="font-semibold">Export your data</h3>
            <p className="text-sm text-agora-500">Download a ZIP of all your posts, friends, and profile info.</p>
            <button onClick={exportData} className="btn-secondary">Export data (ZIP)</button>
          </div>
          <div className="card p-4 space-y-3 border-red-200 dark:border-red-800">
            <h3 className="font-semibold text-red-600">Delete account</h3>
            {deletionScheduledAt ? (
              <>
                <p className="text-sm text-agora-500">
                  Your account is scheduled for deletion on <strong>{formatDate(deletionScheduledAt)}</strong>.
                  {' '}After that, all of your data is permanently removed. You can cancel until then.
                </p>
                <button onClick={() => cancelDelete.mutate()} disabled={cancelDelete.isPending} className="btn-secondary">
                  Cancel deletion
                </button>
              </>
            ) : (
              <>
                <p className="text-sm text-agora-500">Your account will be scheduled for deletion. You have a grace period (30 days unless your instance sets another) to cancel before all data is permanently removed.</p>
                <button onClick={() => { if(confirm('Schedule account deletion? You can cancel it during the grace period.')) requestDelete.mutate() }} disabled={requestDelete.isPending} className="btn-danger">
                  Schedule deletion
                </button>
              </>
            )}
          </div>
        </div>
      )}

      {tab === 'blocked' && (
        <div className="card p-4 space-y-3">
          <h3 className="font-semibold">Blocked users</h3>
          <p className="text-sm text-agora-500">Blocked users cannot see your profile, contact you, or appear in your feed.</p>
          {(blockedData?.blocked || []).length === 0 ? (
            <p className="text-sm text-agora-400 py-4 text-center">You haven't blocked anyone.</p>
          ) : (
            <div className="space-y-2 mt-2">
              {(blockedData?.blocked || []).map((u: any) => (
                <div key={u.id} className="flex items-center gap-3 py-2 border-b border-agora-100 dark:border-agora-700 last:border-0">
                  <div className="w-9 h-9 rounded-full bg-agora-200 dark:bg-agora-700 overflow-hidden flex-shrink-0">
                    {u.avatar_url
                      ? <img src={u.avatar_url} alt="" className="w-full h-full object-cover" />
                      : <span className="w-full h-full flex items-center justify-center font-bold text-agora-600 text-sm">{(u.display_name || u.username)[0].toUpperCase()}</span>}
                  </div>
                  <div className="flex-1 min-w-0">
                    <Link to={`/profile/${u.username}`} className="text-sm font-medium hover:underline">{u.display_name || u.username}</Link>
                    <p className="text-xs text-agora-400">@{u.username}</p>
                  </div>
                  <button
                    onClick={() => { if (confirm(`Unblock ${u.display_name || u.username}?`)) unblock.mutate(u.username) }}
                    disabled={unblock.isPending}
                    className="btn-secondary text-xs py-1 px-3"
                  >
                    Unblock
                  </button>
                </div>
              ))}
            </div>
          )}
        </div>
      )}

      {tab === 'content' && (
        <div className="card p-4 space-y-3">
          <h3 className="font-semibold">Muted keywords</h3>
          <p className="text-sm text-agora-500">
            Posts containing a muted word or phrase are hidden from your timelines, including posts from the
            Fediverse and Bluesky. Matching ignores capitals and whole words only, so muting "cat" does not hide
            "category". It checks the post text, content warning and image description. Muted posts still show in
            Bookmarks, on profiles and in search.
          </p>
          <form
            onSubmit={e => { e.preventDefault(); if (muteWord.trim()) addMute.mutate() }}
            className="flex flex-wrap gap-2"
          >
            <input
              className="input flex-1 min-w-[10rem]"
              placeholder="Word or phrase"
              maxLength={100}
              value={muteWord}
              onChange={e => setMuteWord(e.target.value)}
            />
            <select className="input w-auto" value={muteDays} onChange={e => setMuteDays(e.target.value)} aria-label="Mute duration">
              <option value="0">Forever</option>
              <option value="1">1 day</option>
              <option value="7">7 days</option>
              <option value="30">30 days</option>
              <option value="90">90 days</option>
            </select>
            <button type="submit" disabled={addMute.isPending || !muteWord.trim()} className="btn-primary">Mute</button>
          </form>
          {(mutesData?.mutes || []).length === 0 ? (
            <p className="text-sm text-agora-400 py-4 text-center">You haven't muted any keywords.</p>
          ) : (
            <div className="space-y-2 mt-2">
              {(mutesData?.mutes || []).map((m: any) => (
                <div key={m.id} className="flex items-center gap-3 py-2 border-b border-agora-100 dark:border-agora-700 last:border-0">
                  <div className="flex-1 min-w-0">
                    <p className="text-sm font-medium break-words">{m.keyword}</p>
                    <p className="text-xs text-agora-400">{muteRemaining(m.expires_at)}</p>
                  </div>
                  <button
                    onClick={() => removeMute.mutate(m.id)}
                    disabled={removeMute.isPending}
                    className="btn-secondary text-xs py-1 px-3 flex-shrink-0"
                  >
                    Unmute
                  </button>
                </div>
              ))}
            </div>
          )}
        </div>
      )}

      {tab === 'content' && (
        <div className="card p-4 space-y-3 mt-4">
          <h3 className="font-semibold">Hidden posts</h3>
          <p className="text-sm text-agora-500">
            Posts you've hidden from your own timeline. Hiding is private: the author isn't told, and the post is
            unaffected for everyone else.
          </p>
          {(hiddenData?.posts || []).length === 0 ? (
            <p className="text-sm text-agora-400 py-4 text-center">You haven't hidden any posts.</p>
          ) : (
            <div className="space-y-2 mt-2">
              {(hiddenData?.posts || []).map((p: any) => (
                <div key={p.id} className="flex items-start gap-3 py-2 border-b border-agora-100 dark:border-agora-700 last:border-0">
                  <div className="w-9 h-9 rounded-full bg-agora-200 dark:bg-agora-700 overflow-hidden flex-shrink-0">
                    {p.avatar_url
                      ? <img src={p.avatar_url} alt="" className="w-full h-full object-cover" />
                      : <span className="w-full h-full flex items-center justify-center font-bold text-agora-600 text-sm">{(p.display_name || p.username)[0].toUpperCase()}</span>}
                  </div>
                  <div className="flex-1 min-w-0">
                    <Link to={`/profile/${p.username}`} className="text-sm font-medium hover:underline">{p.display_name || p.username}</Link>
                    {/* Enough to recognise which post this was, not a second
                        feed. line-clamp keeps a long post from turning the
                        management list into a wall of text. */}
                    <p className="text-xs text-agora-500 line-clamp-2 mt-0.5">{p.content || (p.image_url ? '(image)' : '(no text)')}</p>
                  </div>
                  <button
                    onClick={() => unhide.mutate(p.id)}
                    disabled={unhide.isPending}
                    className="btn-secondary text-xs py-1 px-3 flex-shrink-0"
                  >
                    Unhide
                  </button>
                </div>
              ))}
            </div>
          )}
        </div>
      )}
    </div>
  )
}
