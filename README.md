#  songthing

Live lyrics typing game, synced with Spotify. 
Time-synced lyrics provided by [LRC LIB](https://lrclib.net/).

(Works only on MacOS due to reliance on `osascript`)

### Usage
```sh
go build -o songthing main.go
./songthing
```

Then, open Spotify Desktop and play any song. 

### Controls
- `(shift) P` Play/pause
- `(shift) R` Restart
- `(shift) M` Switch mode (char/word)
- `(shift) <` Shift lyrics 0.1 seconds backwards (for lyrics out of sync too late)
- `(shift) >` Shift lyrics 0.1 seconds forwards (for lyrics out of sync too early)

