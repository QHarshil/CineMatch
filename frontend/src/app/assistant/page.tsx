import { Newsreader } from "next/font/google";
import { Suspense } from "react";
import { AssistantView } from "./assistant-view";

// The agent trace's title lists are the only italic serif text, so the italic
// face is declared on this route alone. The lists appear once a run returns,
// so the face is not preloaded.
const newsreaderItalic = Newsreader({
  variable: "--font-newsreader-italic",
  subsets: ["latin"],
  style: "italic",
  display: "swap",
  preload: false,
});

export const metadata = {
  title: "Ask",
  description:
    "A grounded AI assistant that searches the catalog, reads your taste, and recommends only titles it retrieved, with every step shown.",
};

export default function AssistantPage() {
  return (
    <div className={`pt-16 ${newsreaderItalic.variable}`}>
      <Suspense fallback={null}>
        <AssistantView />
      </Suspense>
    </div>
  );
}
