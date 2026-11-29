/*
 * @Description: WebRTC playback component with deterministic session ownership
 * @Version: 2.0
 */
import { FC, useEffect, useRef, useState } from "react";
import { Play, Stop } from "../wailsjs/go/main/App";
import Loading from "./Loading";
import type { PlayResult } from "../wailsjs/go/main/App";

export interface WebRtcPlayerProps {
  url?: string;
}

interface ActiveSession {
  // Bumped on every open()/close() cycle. Async callbacks check it so a late
  // callback from a previous session can never touch the new peer connection.
  generation: number;
  // Backend playback session id; empty until Play() succeeds.
  sessionId: string;
  pc: RTCPeerConnection;
}

const WebRtcPlayer: FC<WebRtcPlayerProps> = (props) => {
  const { url } = props;
  const videoRef = useRef<HTMLVideoElement>(null!);
  const sessionRef = useRef<ActiveSession | null>(null);
  const isLoadData = useRef(false);
  const [loading, setLoading] = useState<boolean>(false);
  const [error, setError] = useState<string>("");

  const onDoubleClick = (): void => {
    if (isLoadData.current) {
      videoRef.current.requestPictureInPicture();
    }
  };

  const onLoadedData = (): void => {
    isLoadData.current = true;
    videoRef.current.play()?.finally(() => setLoading(false));
  };

  // releaseSession tears down one session completely: the WebRTC peer
  // connection is closed and the backend Stop RPC releases its client slot, so
  // a ended session is never counted as an online viewer and its on-demand
  // puller can exit once nobody else is watching.
  const releaseSession = (session: ActiveSession | null): void => {
    if (!session) {
      return;
    }
    try {
      session.pc.close();
    } catch {
      // Peer connection may already be closed; nothing else to do locally.
    }
    if (session.sessionId) {
      // The backend result is idempotent: a second stop for the same session
      // just reports not-found and never revives the session.
      Stop(session.sessionId).catch((e) =>
        console.error(`Stop(${session.sessionId}) failed`, e)
      );
    }
  };

  const open = async (generation: number): Promise<void> => {
    if (!url) {
      return;
    }

    setError("");
    setLoading(true);
    const pc = new RTCPeerConnection();
    const session: ActiveSession = { generation, sessionId: "", pc };
    sessionRef.current = session;

    const isStale = (): boolean =>
      sessionRef.current?.generation !== generation;

    pc.onnegotiationneeded = async (): Promise<void> => {
      try {
        videoRef.current.load();
        videoRef.current.src = "";
        const offer = await pc.createOffer();
        await pc.setLocalDescription(offer);
        if (!pc.localDescription?.sdp || isStale()) {
          return;
        }

        // Play() always returns a JSON envelope. A failure carries an explicit
        // error message instead of an indistinguishable empty string.
        const raw = await Play(url, btoa(pc.localDescription.sdp));
        if (isStale()) {
          return;
        }
        let result: PlayResult;
        try {
          result = JSON.parse(raw) as PlayResult;
        } catch (e) {
          throw new Error(`无法解析播放响应: ${raw}`);
        }
        if (!result.ok || !result.answer || !result.session_id) {
          throw new Error(result.error || "播放会话建立失败");
        }

        session.sessionId = result.session_id;
        // The session may have been closed while the RPC was in flight.
        if (isStale()) {
          releaseSession(session);
          return;
        }
        if (pc.signalingState === "closed") {
          return;
        }
        await pc.setRemoteDescription(
          new RTCSessionDescription({
            type: "answer",
            sdp: atob(result.answer),
          })
        );
      } catch (e) {
        console.error("play negotiation failed", e);
        if (!isStale()) {
          setError(e instanceof Error ? e.message : String(e));
          setLoading(false);
          releaseSession(session);
          if (sessionRef.current === session) {
            sessionRef.current = null;
          }
        }
      }
    };

    pc.ontrack = (event): void => {
      if (isStale()) {
        return;
      }
      const stream = new MediaStream();
      stream.addTrack(event.track);
      videoRef.current.srcObject = stream;
    };

    pc.onconnectionstatechange = (): void => {
      console.log(`connectionState:${pc.connectionState}(${url})`);
    };

    pc.oniceconnectionstatechange = (): void => {
      console.log(`iceConnectionState:${pc.iceConnectionState}(${url})`);
      if (isStale()) {
        return;
      }
      if (
        pc.iceConnectionState === "failed" ||
        pc.iceConnectionState === "closed"
      ) {
        // Full teardown (including backend Stop) before reconnecting, so a
        // retry can never leave a zombie session behind.
        releaseSession(session);
        sessionRef.current = null;
        setLoading(false);
        setError("连接已断开，请重新点击播放");
      }
    };

    pc.addTransceiver("video", { direction: "sendrecv" });
  };

  useEffect(() => {
    if (!url) {
      return;
    }
    // Every url change starts a fresh, distinguishable session generation.
    const generation = (sessionRef.current?.generation ?? 0) + 1;
    void open(generation);

    return () => {
      // Switching URL or unmounting: deterministically release everything the
      // outgoing session owned. The generation check ensures we never close a
      // session that a newer effect run has already installed.
      const session = sessionRef.current;
      if (session && session.generation === generation) {
        releaseSession(session);
        sessionRef.current = null;
      }
      isLoadData.current = false;
      setLoading(false);
    };
  }, [url]);

  return (
    <div className="relative w-full bg-black rounded overflow-hidden">
      {loading && (
        <div className="absolute top-1/2 left-1/2 -translate-x-1/2 -translate-y-1/2 text-white text-2xl">
          <Loading />
        </div>
      )}
      {error && (
        <div className="absolute top-1/2 left-1/2 -translate-x-1/2 -translate-y-1/2 text-red-400 text-base text-center px-4">
          {error}
        </div>
      )}

      <video
        muted
        autoPlay={false}
        controls={false}
        ref={videoRef}
        className="w-full aspect-video align-middle"
        onDoubleClick={onDoubleClick}
        onLoadedData={onLoadedData}
      />
    </div>
  );
};

export default WebRtcPlayer;
