// Static SPA adapter configuration (Dev Plan §11.2, §11.8):
// All routes run client-side and fall back to `index.html` when embedded in guildd at `/app/`.
export const ssr = false;
export const prerender = false;
