import path from "path";

import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

const packageName = (id: string): string | null => {
  const p = id.replace(/\\/g, "/");
  const nm = p.lastIndexOf("node_modules/");

  if (nm === -1) return null;

  const segs = p.slice(nm + "node_modules/".length).split("/");

  return segs[0].startsWith("@") ? segs.slice(0, 2).join("/") : segs[0];
};

export default defineConfig({
  plugins: [react()],
  base: "/",
  resolve: {
    alias: {
      "@": path.resolve(__dirname, "./src"),
    },
  },
  server: {
    port: 3000,
    host: "0.0.0.0",
  },
  build: {
    outDir: "dist",
    sourcemap: false,
    minify: "oxc",
    rollupOptions: {
      preserveEntrySignatures: false,
      experimental: {
        strictExecutionOrder: true,
      },
      output: {
        entryFileNames: "assets/[name]-[hash].js",
        chunkFileNames: "assets/[name]-[hash].js",
        assetFileNames: "assets/[name]-[hash][extname]",
        advancedChunks: {
          includeDependenciesRecursively: false,
          groups: [
            {
              name: "react-vendor",
              priority: 40,
              test: (id: string) => {
                const pkg = packageName(id);

                return (
                  pkg !== null &&
                  ["react", "react-dom", "react-router", "react-router-dom", "scheduler"].includes(pkg)
                );
              },
            },
            {
              name: "xterm-vendor",
              priority: 30,
              test: (id: string) => (packageName(id) || "").startsWith("@xterm/"),
            },
            {
              name: "charts-vendor",
              priority: 20,
              test: (id: string) => {
                const pkg = packageName(id);

                return pkg !== null && (pkg === "recharts" || pkg === "victory-vendor" || pkg.startsWith("d3-"));
              },
            },
            {
              name: "vendor",
              priority: 10,
              test: /node_modules/,
            },
          ],
        },
      },
    },
  },
});
