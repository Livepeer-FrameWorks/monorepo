/**
 * MistServer's reference player (skin "dev"), for comparison with the FrameWorks
 * player. It is the edge's own page in a frame: a tested edge can belong to
 * anyone, so its player.js must not run in this page's origin.
 */
export function MistPlayerFrame({ baseUrl, streamName }: { baseUrl: string; streamName: string }) {
  return (
    <iframe
      className="fwt-mistplayer"
      title="MistServer reference player"
      src={`${baseUrl}/${encodeURIComponent(streamName)}.html?dev=1`}
      sandbox="allow-scripts allow-same-origin"
      allow="autoplay; fullscreen; picture-in-picture"
      referrerPolicy="no-referrer"
    />
  );
}
