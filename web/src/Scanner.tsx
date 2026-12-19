import { useEffect, useRef, useState } from 'react'
import { ImagePlus } from 'lucide-react'
import jsQR from 'jsqr'

function readQR(source: HTMLVideoElement | ImageBitmap) {
  const [width, height] =
    source instanceof HTMLVideoElement
      ? [source.videoWidth, source.videoHeight]
      : [source.width, source.height]
  if (!width || !height) return
  const scale = Math.min(1, 1024 / Math.max(width, height))
  const canvas = document.createElement('canvas')
  canvas.width = width * scale
  canvas.height = height * scale
  const ctx = canvas.getContext('2d')!
  ctx.drawImage(source, 0, 0, canvas.width, canvas.height)
  const frame = ctx.getImageData(0, 0, canvas.width, canvas.height)
  return jsQR(frame.data, frame.width, frame.height)?.data
}

export default function Scanner({ onScan }: { onScan: (value: string) => void }) {
  const video = useRef<HTMLVideoElement>(null)
  const [error, setError] = useState('')
  useEffect(() => {
    let stopped = false
    let timer: number
    let stream: MediaStream | undefined
    function stop() {
      stopped = true
      clearInterval(timer)
      stream?.getTracks().forEach((track) => track.stop())
    }
    async function scan() {
      stream = await navigator.mediaDevices.getUserMedia({ video: { facingMode: 'environment' } })
      if (stopped) return stop()
      video.current!.srcObject = stream
      await video.current!.play()
      if (stopped) return
      timer = window.setInterval(() => {
        const value = readQR(video.current!)
        if (value) {
          stop()
          onScan(value)
        }
      }, 250)
    }
    scan().catch(() => {
      if (!stopped) setError('Camera unavailable. Choose a QR image instead.')
      stop()
    })
    return stop
  }, [onScan])

  async function readFile(file: File) {
    try {
      const image = await createImageBitmap(file)
      const value = readQR(image)
      image.close()
      if (value) return onScan(value)
    } catch {
      setError('Cannot open this image.')
      return
    }
    setError('No QR code found. Try another image.')
  }

  return (
    <div className="scanner">
      <video ref={video} playsInline muted aria-label="Scan the terminal QR code" />
      {error && <p role="alert">{error}</p>}
      <label className="button">
        <ImagePlus /> Choose QR image
        <input
          type="file"
          accept="image/*"
          onChange={(e) => {
            const file = e.target.files?.[0]
            if (file) void readFile(file)
            e.target.value = ''
          }}
        />
      </label>
    </div>
  )
}
