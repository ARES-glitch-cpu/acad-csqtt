export interface Profile {
  provider: string;
  mts_profile: string;
  transport: string;
  fps: string;
  batch_size: string;
  ice_mode: string;
  udp_relay: string;
  role: string;
  share_link: string;
  client_password: string;
  dns: string;
  server: string;
  password: string;
  hashes: string;
  proxy: string;
  proxy_scheme: string;
  proxy_user: string;
  proxy_password: string;
  socks_port: string;
  http_port: string;
  workers: string;
  turn: string;
  obfs: string;
  srtp: string;
  generation: string;
  salt: string;
  internet_mode: string;
  system_proxy: string;
  tun: string;
  max_streams: string;
  vp8_channels: string;
  network_profile: string;
}
export interface Update { version: string; url: string }
export interface State {
  status: string; message: string; active: number; upload: number; download: number;
  uploadKbps: number; downloadKbps: number; streamsActive: number; streamsLimit: number;
  streamsCeiling: number; streamsWaiting: number;
  ip: string; ready: boolean; logs: {time: string; message: string; level: string}[];
  revision: number; update: Update | null; updateChecking: boolean; updateMessage: string;
}
export interface Initial { profile: Profile; state: State; version: string; error: string }
export const defaults: Profile = {
  provider: 'mtslink', mts_profile: '', transport: 'vp8channel', fps: '30',
  batch_size: '64', ice_mode: 'auto', udp_relay: '1',
  role: 'client', share_link: '', client_password: '', dns: '',
  server: '', password: '', hashes: '', proxy: '', proxy_user: '', proxy_password: '',
  socks_port: '1080', http_port: '8080', workers: '6', turn: '', obfs: 'unified', srtp: 'auto',
  generation: '0', salt: '', internet_mode: 'direct', proxy_scheme: 'http', system_proxy: '0', tun: '0', max_streams: '32', vp8_channels: '2', network_profile: 'stable'
};
