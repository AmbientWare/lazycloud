"""Host the callback receiver on LazyCloud when your own app is not ready yet.

Deploy with `lazycloud deploy inbox.app` and put the printed URL plus
`/video-highlights` in CALLBACK_URL in video_highlights/settings.py.
"""

from lazycloud import App, Image

from video_highlights.receiver import SIGNING_KEY, api

app = App("video_highlights_inbox")

receiver = app.asgi(
    name="highlights-receiver",
    image=Image.from_uv("."),
    cpu=0.25,
    memory="256Mi",
    concurrency=8,
    # Callbacks carry a signature, not a workspace token; the route checks it.
    authorized=False,
    secrets=[SIGNING_KEY],
)(api)
