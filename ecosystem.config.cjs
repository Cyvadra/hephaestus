const path = require('node:path')

const root = __dirname

// Optional outbound proxy for the API process. Model providers and web tools
// are the only components that make outbound requests; set HEPHAESTUS_PROXY_URL
// before running `make deploy` when this host needs one. Nothing is injected
// when it is unset, so the processes inherit the environment as-is. The API
// process always reaches DeepSeek's official API (api.deepseek.com) and the
// channels (QQ bot API, notification webhook) directly, whatever these
// variables say (see internal/netproxy).
//
// Do not rely on the PM2 daemon's inherited environment: the daemon can outlive
// several config generations, so each app declares its own environment below.
const PROXY_URL = process.env.HEPHAESTUS_PROXY_URL || ''
const NO_PROXY = process.env.HEPHAESTUS_NO_PROXY || '127.0.0.1,localhost'

const proxyEnv = PROXY_URL
  ? {
      http_proxy: PROXY_URL,
      https_proxy: PROXY_URL,
      HTTP_PROXY: PROXY_URL,
      HTTPS_PROXY: PROXY_URL,
      all_proxy: PROXY_URL,
      ALL_PROXY: PROXY_URL,
      no_proxy: NO_PROXY,
      NO_PROXY: NO_PROXY,
    }
  : {}

// The API runs in two blue/green slots so a deploy can start the new build
// beside the old one: it takes over the listening socket through the handoff
// socket (SO_REUSEPORT is the fallback), then
// scripts/deploy.sh sends the old slot SIGUSR2. It stops accepting traffic,
// finishes its running sessions, and exits 0, which stop_exit_codes keeps
// PM2 from treating as a crash. Each slot runs its own binary so building
// the next release never replaces a running executable.
const apiSlot = (slot) => ({
  name: `hephaestus-api-${slot}`,
  cwd: root,
  script: path.join(root, 'bin', `hephaestus-${slot}`),
  interpreter: 'none',
  env: {
    ...proxyEnv,
    GIN_MODE: 'release',
    HEPHAESTUS_LISTEN_ADDR: '127.0.0.1:9016',
    // A restarted slot replaces its crashed predecessor's registration.
    HEPHAESTUS_INSTANCE_SLOT: slot,
  },
  autorestart: true,
  stop_exit_codes: [0],
  restart_delay: 3000,
  max_restarts: 10,
  kill_timeout: 10000,
  time: true,
})

module.exports = {
  apps: [
    apiSlot('blue'),
    apiSlot('green'),
    {
      name: 'hephaestus-web',
      cwd: path.join(root, 'frontend'),
      script: 'npm',
      args: 'run preview',
      interpreter: 'none',
      env: {
        ...proxyEnv,
        NODE_ENV: 'production',
      },
      autorestart: true,
      restart_delay: 3000,
      max_restarts: 10,
      kill_timeout: 5000,
      time: true,
    },
  ],
}
