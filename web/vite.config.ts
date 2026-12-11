import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// Served by ociless at /ui/ and embedded into the binary. File names are
// fixed (no hashes), like the sqliteless explorer.
export default defineConfig({
  base: "/ui/",
  plugins: [react()],
  build: {
    outDir: "../ui/dist", // emptied on build; the build script puts .gitkeep back for go:embed
    emptyOutDir: true,
    assetsInlineLimit: 0,
    chunkSizeWarningLimit: 800, // MSAL is most of it
    rollupOptions: {
      output: {
        entryFileNames: "assets/app.js",
        chunkFileNames: "assets/app-[name].js",
        assetFileNames: "assets/app[extname]",
      },
    },
  },
  server: {
    // npm run dev: proxy the API to a local ociless (go run ./cmd/ociless serve)
    proxy: { "^/(?!ui).*": "http://localhost:5000" },
  },
});
