import { Slot } from "@radix-ui/react-slot";
import { cva, type VariantProps } from "class-variance-authority";
import { useEffect, useRef, useState, type ComponentPropsWithoutRef, type ReactNode } from "react";
import { Link } from "@tanstack/react-router";
import { ArrowRight, ArrowUpRight } from "lucide-react";

import { Button } from "@/components/ui/button";
import { useAuthToken } from "@/hooks/use-auth-token";
import { signInHref } from "@/lib/queries/auth";
import { cn } from "@/lib/utils";
import { CloudMascot, FireworksOverlay } from "./CloudMascot";
import { MarketingReveal } from "./MarketingReveal";

export type MarketingRoute =
  "/" | "/platform" | "/pricing" | "/legal/privacy" | "/legal/terms" | "/dashboard";

export const sectionPadding = "py-18 sm:py-22 lg:py-28";

export const section = cn("border-t border-input bg-background", sectionPadding);

export const shell =
  "ml-[max(var(--marketing-gutter),env(safe-area-inset-left),calc((100%_-_var(--container-site))/2))] w-auto max-w-site mr-[max(var(--marketing-gutter),env(safe-area-inset-right),calc((100%_-_var(--container-site))/2))]";

export function MarketingHero({
  children,
  className,
  overlay,
}: {
  children: ReactNode;
  className?: string;
  overlay?: ReactNode;
}) {
  const [entered, setEntered] = useState(false);
  const [fontsReady, setFontsReady] = useState(false);

  useEffect(() => {
    let mounted = true;
    void document.fonts.ready.then(() => {
      if (mounted) setFontsReady(true);
    });
    return () => {
      mounted = false;
    };
  }, []);

  return (
    <section
      className={cn(
        "marketing-hero relative overflow-hidden border-b border-border bg-background",
        className,
      )}
      data-hero-entered={entered}
      data-fonts-ready={fontsReady}
      onFocusCapture={() => setEntered(true)}
      onAnimationEnd={(event) => {
        if (event.animationName === "marketing-enter-panel") setEntered(true);
      }}
    >
      <div className="marketing-grid-field" aria-hidden="true" />
      <div
        className={cn(
          shell,
          "marketing-hero-content relative z-2 grid grid-cols-[0.84fr_1.16fr] items-center gap-10 sm:gap-12 lg:gap-8 xl:gap-16 max-lg:grid-cols-1",
        )}
      >
        {children}
      </div>
      {overlay}
    </section>
  );
}

const marketingCardVariants = cva("overflow-hidden rounded-md border", {
  variants: {
    surface: {
      flat: "border-input bg-background-subtle/78",
      frame: "surface-frame",
      raised: "surface-raised",
      inset: "surface-inset",
    },
  },
  defaultVariants: { surface: "flat" },
});

export function MarketingCard({
  asChild = false,
  className,
  surface,
  ...props
}: ComponentPropsWithoutRef<"div"> &
  VariantProps<typeof marketingCardVariants> & { asChild?: boolean }) {
  const Component = asChild ? Slot : "div";
  return (
    <Component
      data-marketing-card=""
      className={cn(marketingCardVariants({ surface }), className)}
      {...props}
    />
  );
}

export function StatusDot() {
  return <i className="size-1.5 rounded-full bg-positive" />;
}

export function MarketingButton({
  to,
  hash,
  children,
  endIcon,
}: {
  to: MarketingRoute;
  hash?: string;
  children: ReactNode;
  endIcon: ReactNode;
}) {
  return (
    <Button
      asChild
      size="lg"
      variant="secondary"
      className="marketing-button-link justify-between text-foreground [@media(pointer:coarse)]:min-h-11 max-[479px]:w-full"
    >
      <Link
        to={to}
        hash={hash}
        onClick={() => {
          if (hash) {
            document.getElementById(hash)?.scrollIntoView({ block: "start" });
          }
        }}
      >
        <span>{children}</span>
        {endIcon}
      </Link>
    </Button>
  );
}

export function GetStartedButton({
  className,
  label = "Get started",
  variant = "default",
}: {
  className?: string;
  label?: string;
  variant?: "default" | "secondary";
}) {
  const token = useAuthToken();
  const content = (
    <>
      <span>{token ? "Dashboard" : label}</span>
      {token ? <ArrowRight aria-hidden="true" /> : <ArrowUpRight aria-hidden="true" />}
    </>
  );

  return (
    <Button
      asChild
      size="lg"
      variant={variant}
      className={cn(
        "marketing-button-link justify-between [@media(pointer:coarse)]:min-h-11 max-[479px]:w-full",
        variant === "default" && "marketing-action-primary",
        className,
      )}
    >
      {token ? (
        <Link to="/dashboard">{content}</Link>
      ) : (
        <a href={signInHref("/dashboard")}>{content}</a>
      )}
    </Button>
  );
}

const headingPlace = {
  left: "",
  center: "mx-auto text-center [&_p]:mx-auto",
  right: "ml-auto",
};

export function SectionHeading({
  title,
  body,
  place = "left",
}: {
  title: ReactNode;
  body?: string;
  place?: keyof typeof headingPlace;
}) {
  return (
    <MarketingReveal
      className={cn("relative mb-10 max-w-3xl sm:mb-12 lg:mb-14", headingPlace[place])}
    >
      <h2 className="text-title text-balance">{title}</h2>
      {body ? (
        <p className="mt-4 max-w-prose text-base leading-relaxed text-muted-foreground sm:mt-5 sm:text-lg">
          {body}
        </p>
      ) : null}
    </MarketingReveal>
  );
}

export function FinalCta({
  title,
  body,
  mascot = false,
}: {
  title: ReactNode;
  body: string;
  mascot?: boolean;
}) {
  const fireworks = useRef<HTMLCanvasElement>(null);
  return (
    <section className="relative overflow-hidden border-t border-input bg-background">
      <MarketingReveal
        className={cn(
          shell,
          sectionPadding,
          "relative z-2 flex flex-col items-center justify-center text-center [@media(max-height:500px)]:py-12",
          mascot && "min-h-[clamp(32rem,75svh,43.125rem)] [@media(max-height:500px)]:min-h-[27rem]",
        )}
      >
        {mascot && <CloudMascot fireworks={fireworks} className="relative mb-4 h-32 w-44" />}
        <h2 className="relative max-w-4xl text-display text-balance">{title}</h2>
        <p className="relative mt-5 max-w-prose text-base leading-relaxed text-muted-foreground sm:mt-6 sm:text-lg">
          {body}
        </p>
        <div className="mt-8 flex w-full max-w-sm justify-center sm:w-auto sm:max-w-none">
          <GetStartedButton />
        </div>
      </MarketingReveal>
      {mascot && <FireworksOverlay canvas={fireworks} />}
    </section>
  );
}
