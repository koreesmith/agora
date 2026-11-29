# Moving Accounts

You can bring a Mastodon (or other Fediverse) account into Agora with its followers, move your Agora account to another account, and keep following the same people when someone you follow moves.

Moving works across the Fediverse: Mastodon, Pleroma, Akkoma, GoToSocial and other Agora instances. Bluesky accounts cannot be moved this way.

You will find everything under **Settings → Migration** on the web, and **Settings → Moving accounts** in the app.

## What moves, and what does not

| | Moves? |
|---|---|
| **Your followers** | Yes, if their server supports moving accounts. Followers on servers that do not stay on your old account. |
| **The accounts you follow** | Not on their own. Export the list from your old account and import it on the new one. |
| **Your posts** | Not on their own. You can import your public posts from a Mastodon archive (see below). The old ones stay on the old account either way. |
| **Friends, groups, albums, custom feeds** | No. These are Agora's own, and stay on the Agora account. |
| **Likes, replies and boosts** | No. |

## Moving to Agora

1. In **Settings → Migration**, add your old account (for example `you@mastodon.social`) under **Your other accounts**. This tells other servers that the two accounts are the same person. You can add up to four.
2. On your old account, start the move. In Mastodon this is **Preferences → Account → Move to a different account**. Enter your Agora handle, which the Migration page shows (for example `you@your-agora.example`).
3. Your followers' servers move them over to your Agora account. This can take a little while.
4. Import the accounts you follow (see below).
5. If you want your old posts here too, import your Mastodon archive (see below).

If your Agora profile is private, followers do not come across. A private profile does not take Fediverse followers.

## Moving away from Agora

1. On the account you are moving **to**, add your Agora handle as an alias first. In Mastodon this is **Preferences → Account → Moving from a different account**. The Migration page shows your Agora handle and says if the alias is missing.
2. In **Settings → Migration → Moving away from this account**, enter the new account.
3. Read the warnings. Type your username to confirm, then choose **Move my account**.

What it costs you:

- Your followers move only if their server supports moving accounts.
- The accounts you follow do not move on their own (export your list first).
- Your posts stay here.
- Your friends, groups, albums and custom feeds stay here.
- If you have Bluesky switched on, your Bluesky account stops receiving your posts from Agora. It stays online but goes quiet, and its Bluesky followers do not move.
- You cannot move again for 30 days.

After you move, your Agora account stays as a **redirect**. It points to the new account, sends nothing new to the Fediverse, and turns away new followers. You can still sign in, read your posts and export your data. **Do not delete the account.** It is how other servers find out where you went.

## Following the same people

Moving carries your followers, but not who you follow. To bring that across:

1. On your old account, export your follows. In Mastodon: **Preferences → Import and export → Export → Follows**.
2. In **Settings → Migration → Accounts you follow**, import the file. On the phone, paste the accounts instead, one per line, or paste the file as it is.
3. Agora works through the list in the background, which can take a while for a long one, and shows how it is going. You can leave the page and come back.

When it finishes you will see how many were followed, how many are **waiting for approval**, and which were skipped or could not be found. Accounts that review their followers show as waiting until they accept you.

You can also export your Agora follows as the same kind of file, to take to another server.

Limits: one import at a time, up to 20,000 accounts a file.

## Bringing your old posts

You can bring your public posts from Mastodon onto your Agora account, with their original dates.

1. In Mastodon, request your archive (**Preferences → Import and export → Request your archive**). When it is ready, download it.
2. In **Settings → Migration → Your old posts**, choose the archive file and import it. This is on the web only.
3. Agora unpacks it and works through your posts in the background. You can leave the page and come back to see how it is going.

What comes in: your own public posts that are not replies, with their pictures, descriptions and content warnings, dated as they were first written.

What does not: boosts, replies, polls, posts that were not public, and videos. A post that is only a video is skipped, and a post with text and a video comes in without the video. The links, replies and likes from the old server stay behind.

Imported posts are **quiet**. They are not sent to your followers or to Bluesky, they do not notify anyone, and with an old date they do not appear in anyone's feed as new. They are on your profile, in date order. Importing the same archive again does not make copies.

If the archive is too large to send, unpack it and choose just the `outbox.json` file inside. That brings in the text of your posts, without the pictures.

## When someone you follow moves

If someone you follow moves to a new account, you follow the new account automatically, with the same notification settings. You get a notification saying where they went. If the new account approves its followers, you keep following the old one until it accepts you.

## Friends

Friendships do not move. If a friend moves to a new Agora account, you are told, and you send the new account a friend request, which they accept like any other. Friends-only posts stay on the old account.

## Questions

**Can I undo an import of my old posts?** Delete the posts you do not want, as you would any post. There is no single undo.

**Can I undo a move?** Not directly. Your old account keeps pointing to the new one. After 30 days you can move again, to a different account.

**Why is my new account locked and followers are waiting?** Accounts that review their followers may ask moving followers to be approved again, depending on the server. Check your follow requests on the new account.

**I moved but some followers did not follow me.** Their servers may not support moving accounts. They stay on the old account, and you can tell them where you went.
