import { useRef } from "react";
import { ArrowUpRight } from "lucide-react";
import { Button } from "@/components/ui/button";
import { EXAMPLES_URL } from "@/lib/env";
import { CloudMascot, FireworksOverlay } from "./CloudMascot";
import { GetStartedButton, MarketingHero } from "./MarketingPrimitives";
import "./cloudHero.css";

export function CloudHero() {
  const fireworks = useRef<HTMLCanvasElement>(null);

  return (
    <MarketingHero className="cloud-hero" overlay={<FireworksOverlay canvas={fireworks} />}>
      <div>
        <h1 className="text-display max-[340px]:text-title">
          Infrastructure
          <br />
          for{" "}
          <span className="text-brand">
            agentic
            <br />
            development.
          </span>
        </h1>
        <p className="mt-6 max-w-lg text-base leading-relaxed text-pretty text-muted-foreground sm:text-lg">
          Define APIs, scheduled jobs, and GPU workloads in Python. Test locally, then deploy the
          same code from your terminal, CI, or coding agent.
        </p>
        <div className="cloud-actions">
          <GetStartedButton />
          <Button asChild size="lg" variant="secondary" className="marketing-button-link">
            <a href={`${EXAMPLES_URL}/index`}>
              Explore examples <ArrowUpRight aria-hidden="true" />
            </a>
          </Button>
        </div>
      </div>
      <CloudMascot fireworks={fireworks} className="cloud-stage" />
    </MarketingHero>
  );
}
