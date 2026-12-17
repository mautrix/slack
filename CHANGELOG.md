# v26.12

* Added bridging starred conversations as favorites on Matrix.
* Added mark unread bridging.
* Added periodic refresh for Gravatar-backed user avatars.
* Added bridging for Slack table and image blocks.
* Changed emoji sync to only look up missing emojis instead of resyncing
  everything when an unknown emoji is encountered.
* Fixed some types of URL previews not being bridged properly from Slack.
* Fixed channel info being potentially outdated when rejoining a channel that
  was previously bridged.
* Fixed link preview titles having Slack markup.
* Fixed user mention pills being empty if the mentioned user's ghost hadn't been
  synced yet.

# v26.11

* Added support for custom group DM names.
* Added support for bridging thread read receipts.
* Added better formatting for rich text date elements from Slack.
* Added minimal support for rendering action buttons from Slack messages
  (clicking non-link buttons still requires using Slack).
* Added notices for huddles ending.
* Added support for handling thread roots being tombstoned (where the content is
  deleted, but the message remains to allow using the thread).
* Changed channel info bridging to use description as topic when topic is empty
  (yes, Slack has both a channel topic and a channel description).
* Changed channel mention handling to use DM names too.
* Changed app unfurls to be bridged as link previews instead of the default
  attachment handling.
* Changed link preview handling to parse mrkdwn in preview descriptions.
* Changed canvas bridging from Slack to send a link instead of a file.
* Changed avatar bridging to use 512px thumbnails instead of the full-res
  originals, which may be very large.
* Fixed bridging messages that start out with nothing bridgeable and are later
  edited to have content.
* Fixed certain types of edits not being bridged properly.
* Fixed room name/avatar changes being echoed when sent from Matrix.
* Fixed reaction redactions from Matrix being marked as failed if Slack returns
  a `no_reaction` error.
* Fixed messages not being backfilled after a disconnection where Slack refuses
  to resume sending events from the last received one.
* Fixed some bot infos being refetched on every message as Slack always returns
  `bot_not_found` for them.
* Fixed emoji pruning failing on SQLite in workspaces with more than 32k custom
  emojis.
* Fixed some cases where conversion of slack permalinks from/to matrix.to links
  didn't work correctly.
* Fixed member names not being sorted correctly when generating group DM name.

# v26.10

* Added support for using direct media for normal attachments.
* Added automatic retries on request errors to Slack.
* Added support for bridging attachment mentions as links.
* Changed login to ignore errors fetching latest version info.
* Fixed backfill sending thread messages in the wrong order.
* Fixed Slack Connect users not getting avatars.
* Removed last bits of legacy provisioning API.

# v26.09

* Bumped minimum Go version to 1.26.
* Fixed user resync loop not stopping when the Slack client disconnects.
* Removed legacy migration support. Upgrading directly from pre-v0.1.0 versions
  is no longer supported.

# v26.08

* Added support for user group mentions.
* Added support for using direct media for workspace emojis.
* Added config option to only bridge DMs.
* Added native password login support.
  * Password login may require a CAPTCHA, in which case it won't work with bot
    commands. Manual token login is still recommended.
* Updated message bridging to convert Slack message links to matrix.to links if
  the linked message was already bridged.

# v26.07

* Updated Docker image to Alpine 3.24.
* Added better bridging for forwarded messages and message links.
* Fixed bots being unnecessarily removed from DMs on every resync.
* Fixed waiting for unfinalized files when receiving messages from Slack.
* Fixed files being sent to Slack before the upload was finalized.

# v26.06

* Added support for adding/removing channel members from Matrix.
* Added real-time bridging of channel and user name changes from Slack.
* Changed power levels to allow changing channel names and topics.

# v26.05

* Added support for importing all Slack workspace emojis as a Matrix image pack.
* Fixed voice messages from Matrix showing up as blank videos on Slack.
* Fixed bot info not being synced correctly in some cases.

# v26.04

* Changed code block bridging to use `\n` instead of `<br>` for newlines.

# v26.03

* Added support for bridging profile time zone from Slack
  (disabled by default on servers without a batch profile update endpoint).

# v26.02

* Bumped minimum Go version to 1.25.
* Updated Docker image to Alpine 3.23.

# v25.11

* Added retrying for file uploads on network error.
* Fixed media messages not being bridged correctly if the mime type is missing.

# v25.10

* Switched to calendar versioning.
* Added automatic fetching of channel info when parsing channel mentions, so
  the mention is converted to the channel name instead of showing the raw ID.
* Fixed file name of external images (like gifs) bridged from Slack
  (thanks to [@twouters] in [#70]).
* The deletion of the legacy provisioning API was postponed, but they are
  still deprecated.

[@twouters]: https://github.com/twouters
[#70]: https://github.com/mautrix/slack/pull/70

# v0.2.3 (2025-08-16)

* Deprecated legacy provisioning API. The `/_matrix/provision/v1` endpoints will
  be deleted in the next release.
* Bumped minimum Go version to 1.24.

# v0.2.2 (2025-07-16)

* Updated Docker image to Alpine 3.22.

# v0.2.1 (2025-04-16)

* Fixed auto-linkification in outgoing messages of links whose top-level domain
  contains another shorter top-level domain (e.g. `.dev` which contains `.de`).

# v0.2.0 (2025-03-16)

* Bumped minimum Go version to 1.23.
* Added support for signaling supported features to clients using the
  `com.beeper.room_features` state event.
* Changed mention bridging to never bridge as matrix.to URLs.
* Fixed edits being bridged multiple times if a single chat had multiple
  logged-in Matrix users.

# v0.1.4 (2024-12-16)

* Switched to new API for loading initial chats.
* Updated Docker imager to Alpine 3.21.

# v0.1.3 (2024-11-16)

* Fixed bridged code blocks not being wrapped in a `<code>` element.
* Fixed login command not url-decoding cookies properly.

# v0.1.2 (2024-10-16)

* Fixed bridging newlines in plaintext messages from Matrix to Slack
  (thanks to [@redgoat650] in [#61]).
* Fixed invalid auth not being detected immediately in some cases.

[@redgoat650]: https://github.com/redgoat650
[#61]: https://github.com/mautrix/slack/pull/61

# v0.1.1 (2024-09-16)

* Dropped support for unauthenticated media on Matrix.
* Changed incoming file bridging to roundtrip via disk to avoid storing the
  entire file in memory.
* Fixed sending media messages to Slack threads.

# v0.1.0 (2024-08-16)

Initial release.

Note that when upgrading from an older version, the config file will have to be
recreated. Migrating old configs is not supported. If encryption is used, the
`pickle_key` config option must be set to `maunium.net/go/mautrix-whatsapp` to
be able to read the old database.
