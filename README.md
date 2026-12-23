# Listen Together

Play a song with one friend on two Shanling Q2 players. Each Q2 plays its own file. You can be on different Wi-Fi networks. The players use a room code to find each other, then talk directly. There is no account or Q2 server.

## Install

Use Q2 Pod with the `player` and `field` card app capabilities on both devices. Install **Listen Together** from **Library → App Store** or unzip [listen-together.zip](https://github.com/DiamondBond/q2-listen-together/releases/latest/download/listen-together.zip) at the root of each card. Keep the leading dot in `.listen-together/`. Connect both players to Wi-Fi, check the time and date, and connect headphones or another output.

## Listen

1. Open **Library → Apps → Listen Together**. One person chooses **Create room** and shares the five-character code privately. The invitation lasts three minutes.
2. The other person picks **Join with code** and enters the code, for example `B7K3M`. Uppercase and lowercase both work. Both devices need version 0.1.1 or later. Joining allows the host to start a matching song on your player.
3. The host can use **Search songs** or **Choose song** in the room. Search matches words in filenames and folder names in any order, ignoring case. For example, typing “glass live” finds “Live/Sea Glass.flac”. **Choose song** browses folders containing music. Results appear as the host’s card is scanned and stay private. **Play current song** still works for a local song already selected in Q2 Pod.
4. Select a song to check for an identical copy on the other Q2, even under another name. If the guest needs a copy, **Send song** appears on the same screen. You can skip the full card comparison.
5. To find all songs in common, choose **Compare cards** on one Q2 and **Accept card comparison** on the other. Open **Shared songs** on either Q2. Matches appear as the scan runs, under the names on your own card. The host chooses a song.

**Starting a shared song replaces both playback queues with that one song and starts at the beginning.** The host can use **Play / Pause**, the side button or Now Playing’s scrub control. Volume stays independent. The host can search or browse for another song while listening. Changing to a different song outside the app ends sync for the previous song. **Leave room** ends the connection and pauses the shared song if it is still playing.

The app holds Wi-Fi and standby while pairing or connected. Leaving the menu keeps the room open. After a disconnect, create a fresh room.

## Send a missing song

Use **0.3.0 or later** on the host to search and browse in the room. Both Q2s need **0.2.0 or later** to transfer files. If your friend already has an identical copy, including tags and artwork, playback starts directly.

1. When no identical copy is found, the host can choose **Send song**. This shows the guest the filename and size. Only offer music you have permission to share.
2. The guest chooses **Save and play** or **Decline**. Accept files only from someone you trust. The guest keeps the entire file, including its embedded tags and artwork, in `Music/ListenTogether/`. If the name is taken, the app adds a number.
3. Both players show progress. The guest checks the size and SHA-256 digest as the file arrives. The players wait for the complete, verified copy before they start together. A slow connection makes the initial wait longer. Playback uses the local files.

Either player can cancel. A cancelled or disconnected transfer removes the partial download. To retry, offer the song again from the beginning. On a power loss a hidden `.part` file can remain in the destination folder. The app skips these files. Transfers support a single music file under 4 GiB with a card-safe filename up to 240 bytes. Leave at least 1 MiB free beyond the file size.

## Matching

The file must match byte for byte, including embedded art and tags. Different encodings or tag edits produce different hashes. The players skip hidden folders, links, playlists and non-music files. The scan covers up to 30,000 music files per card. CUE segments and streaming sources are outside the player interface used here.

The full comparison starts after both people opt in. First the players compare keyed file sizes. Only files with a possible match need a SHA-256 pass. The first scan can take time on a large card. Each player caches hashes by path, size and modification time in `.q2/apps/listen-together/hashes.tsv`, or in `.listen-together/hashes.tsv` before Q2 Pod moves the app. To force a new scan, leave the room, remove that file over USB and pair again. Each player reads the selected song again before a shared start. A stale cache entry cannot authorize playback.

## Connections and privacy

- The code is generated on the host. The first character selects a public relay topic. The players use [CPace](https://pkg.go.dev/github.com/mendsec/cpace) to check the code and derive fresh keys for AES-256-GCM encryption and song comparison. The four remaining characters have no public verifier. A room allows one exchange. A typo or two pairs using the same topic at once may require a fresh code. Both players dial five public Nostr relays in parallel. One common relay that accepts subscriptions and writes is sufficient. The app signs ephemeral events with throwaway keys using [NIP-01](https://github.com/nostr-protocol/nips/blob/master/01.md). The encrypted offer and answer carry the WebRTC session descriptions, including network candidates.
- Relays can see the IP address connecting to them, the room topic and public key exchange, event timing and encrypted content. They may log those. STUN servers also see the requesting address. The two players learn each other’s network addresses. Only share the code with someone you trust.
- The players close relay connections when the direct WebRTC data channel opens. Normal playback and comparison exchange control messages and matching information. **Send song** shares the filename with the guest. Only after **Save and play** does the host send the file over the same encrypted direct channel. Directory paths and the hash cache stay local. Comparison uses room-specific HMAC-SHA-256 tokens. A peer can infer counts and test guesses for content it knows. Playing a single song discloses its byte count and a token for that song to the guest.
- After **Code accepted**, each Q2 gives the connection 20 seconds. You can see whether it is finding addresses, waiting for the host, testing the direct link or securing it. If the room times out before the code is accepted, check both clocks, Wi-Fi and the code.
- The host estimates the difference between the players’ monotonic clocks with round trips and schedules a future start on both. Q2 Pod exposes elapsed time and seeking in whole seconds. The guest corrects differences of two seconds or more during playback and follows a paused position to the second. Decoder startup and output latency, especially Bluetooth, can still cause an audible offset.

## If you can’t connect

- **No direct connection** means the players couldn’t reach one another. If the app found no public address, the network may be preventing address discovery. Even with public addresses, some routers or carriers block direct UDP or assign a different port for every destination. Listen Together uses no TURN relay.
- Move one Q2 to different Wi-Fi or a phone hotspot, create a new room and try again. If that fails, try changing the other Q2’s network. If the players are together, try the same non-guest Wi-Fi. A hotspot can also restrict direct connections.
- **No reply from the host** means the guest did not receive the encrypted answer. Check the host’s screen and create a fresh room on a stable connection.

## Build

Use Go 1.26.10 or later and Python 3. The first build downloads the modules pinned in `go.mod` and `go.sum`.

```sh
go test -race ./...
go vet ./...
./build.sh
```

The build writes `dist/listen-together.zip` with the launcher, manifest, notices and static MIPS little-endian soft-float binary. The packager checks the ELF ABI and sets the Q2’s NaN2008 flag. Publish the ZIP under a fresh version tag for each release. The Q2SPOT/1 implementation and packager come from q2-filebrowser via q2-deck, under the MIT license in [internal/LICENSE](internal/LICENSE). Listen Together uses GPL-3.0-only.
