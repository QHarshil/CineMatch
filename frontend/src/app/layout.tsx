import type { Metadata, Viewport } from "next";
import { Fraunces, Newsreader, Inter, JetBrains_Mono } from "next/font/google";
import { AuthProvider } from "@/lib/auth-context";
import { Header } from "@/components/header";
import { PageViewTracker } from "@/components/page-view-tracker";
import { ToastProvider } from "@/components/toast";
import "./globals.css";

// Variable fonts cover every weight in one file per style. Only Newsreader,
// the body copy, is preloaded; the rest swap in when first used.
const fraunces = Fraunces({
  variable: "--font-fraunces",
  subsets: ["latin"],
  display: "swap",
  preload: false,
});

// Italic is kept for the assistant trace's title lists.
const newsreader = Newsreader({
  variable: "--font-newsreader",
  subsets: ["latin"],
  style: ["normal", "italic"],
  display: "swap",
});

const inter = Inter({
  variable: "--font-inter",
  subsets: ["latin"],
  display: "swap",
  preload: false,
});

const jetbrainsMono = JetBrains_Mono({
  variable: "--font-jetbrains-mono",
  subsets: ["latin"],
  display: "swap",
  preload: false,
});

export const metadata: Metadata = {
  title: {
    default: "CineMatch",
    template: "%s · CineMatch",
  },
  description:
    "A film and TV recommender with a grounded AI assistant: hybrid search over the catalog, pgvector retrieval, and a LambdaMART re-ranker.",
};

// Matches --background so the mobile browser bar blends with the page.
export const viewport: Viewport = {
  themeColor: "#0d0f14",
  colorScheme: "dark",
};

export default function RootLayout({
  children,
}: Readonly<{
  children: React.ReactNode;
}>) {
  return (
    <html
      lang="en"
      className={`${fraunces.variable} ${newsreader.variable} ${inter.variable} ${jetbrainsMono.variable} h-full antialiased`}
    >
      <body className="min-h-full flex flex-col">
        <AuthProvider>
          <ToastProvider>
            <Header />
            <PageViewTracker />
            <main className="flex-1">{children}</main>
          </ToastProvider>
        </AuthProvider>
      </body>
    </html>
  );
}
