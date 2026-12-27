# steamid.gg
A simple steamID lookup tool using golang HTML templates, accessible at https://steamid.gg or https://steamid.gay


## Routes

Every page has a JSON twin under `/api/` that takes the same parameters.

| HTML | JSON | Description |
|---|---|---|
| `GET /resolve?q=<query>` | `GET /api/resolve?q=<query>` | Resolve any query and redirect (302) to the matching `user` route |
| `GET /user/{steamid64}` | `GET /api/user/{steamid64}` | Player info |

`q` may be a SteamID64, SteamID32 (`STEAM_0:0:11101`), SteamID3 (`[U:1:22202]`), a
`steamcommunity.com/profiles/...` or `steamcommunity.com/id/...` URL, or a bare custom URL
(vanity) name.

```sh
curl -L 'https://steamid.gay/api/resolve?q=gabelogannewell'
```

If `/api/resolve` can't resolve the query it returns a JSON error instead of redirecting
(`/resolve` redirects back to `/` with the error shown):

| Status | Meaning |
|---|---|
| 400 | Missing `q`, longer than 128 bytes, or doesn't look like any supported format |
| 404 | Query looked like a vanity name/URL but no Steam user has it |
| 502 | Steam Web API failed while resolving a vanity name |

```json
{"Error": "no matching steam user", "MatchedAs": "Custom URL Name"}
```

`/api/user/{steamid64}` returns `400 {"Error": "invalid steamid64"}` if the ID isn't an individual
account's SteamID64; `/user/{steamid64}` redirects back to `/` with the error shown.
