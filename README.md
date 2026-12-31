# mautrix-zalo

A Matrix-Zalo puppeting bridge: read and answer your Zalo chats from any Matrix client.

Built on [zca-go](https://github.com/panoti/zca-go), the unofficial Zalo Web API in Go, and
[mautrix-go](https://github.com/mautrix/go).

> [!WARNING]
> Zalo has no official API for personal accounts. Using this can get your account restricted or banned.
> Zalo allows one web session per account: opening Zalo Web or Zalo PC takes the session away from the bridge.

## Features

| | Zalo → Matrix | Matrix → Zalo |
|---|---|---|
| Text, styles, mentions, replies | ✔ | ✔ |
| Zalo's own emoji (`:v`, `/-strong`) | as the closest emoji | ✔ |
| Photos, GIFs, videos and files, with captions | ✔ | ✔ |
| Voice messages | ✔ | ✔ |
| Stickers | ✔ | Zalo's own; others as a photo |
| Your sets of stickers, in the picker of apps that read `im.ponies.room_emotes` (FluffyChat) | ✔ | |
| Reactions | ✔ | those that Zalo has |
| Reactions from before the sync, as far back as Zalo has them | ✔ | |
| Muted chats and unread marks | ✔ | ✔ if your server passes them on, see below |
| Pinned chats, as favourites | ✔ | ✔ if your server passes them on, see below |
| Pinned messages | ✔; notes, polls and old messages through a short notice | ✔ for everybody in the chat |
| Recalled messages, read receipts | ✔ | ✔ |
| Typing | ✔ | ✔ |
| Location | ✔ | as a link to a map |
| Contact cards, polls, reminders, calls | as text | |
| Messages that disappear | ✔ | |
| Group name and picture | ✔ | ✔ |
| Group members and roles | ✔ | |
| Messages sent from your phone, or missed while offline | ✔ | |
| Latest, pinned and unread chats, with the messages of the last two weeks, from your phone | ✔ | |

Zalo has no way to edit a message.

## Installation

You need a Matrix homeserver you can register an appservice on. A PostgreSQL database is recommended.

```sh
docker run --rm --entrypoint mautrix-zalo ghcr.io/panoti/mautrix-zalo:v0.6.1 -e -c /dev/stdout > config.yaml
```

Edit `config.yaml`, set `network.session_key` to the output of `openssl rand -hex 32`, then create the registration
and start the bridge as described in the [mautrix documentation](https://docs.mau.fi/bridges/go/setup.html).

To build it yourself you need Go 1.26 and a C compiler. The bridge needs `ffmpeg` to convert voice messages, videos and
moving stickers:

```sh
GOEXPERIMENT=jsonv2 go build -tags goolm ./cmd/mautrix-zalo
```

## Usage

Start a chat with the bridge bot and send `login qr`, then scan the code with the Zalo app. The bridge then asks your phone for
the latest chats: keep Zalo open there and agree. `sync` does that again later. If the connection drops meanwhile, it goes on
by itself. Other chats appear when their next message arrives, or right away with `open <part of a name>`. `start-chat <phone
number>` finds someone new. `help` lists every command.

The sets of stickers installed in Zalo are in your app's picker, which needs double puppeting and
`bridge.personal_filtering_spaces`. `stickers` lists them, `stickers find <words>` searches Zalo's store, and `stickers add` and
`stickers remove` change only what is in Matrix.

Muted chats, unread marks and pinned chats need double puppeting too, and `bridge.mute_only_on_create: false` and
`bridge.tag_only_on_create: false` if they should follow later changes. For the way back, your server has to send your account data to the bridge as `com.beeper.room_account_data` in its
transactions. Beeper's server does that; with others you need a helper that does.

If Zalo Web takes over, the bridge says so and stops. Send `reconnect` to continue.

## License

Copyright (C) 2026 Thanh Pham

[AGPL-3.0-or-later](LICENSE), like the other mautrix bridges.
