import { Section, SectionContainer } from "@/components/ui/section";
import config from "../../config";
import { MarketingHero, MarketingScrollProgress, SectionDivider } from "@/components/marketing";
import { ABUSE_NOTICE_KINDS, abuseNoticeMailto } from "@/lib/abuseNotice";

const linkClass = "text-accent underline";

const AbuseEmail = () => (
  <a href={`mailto:${config.abuseEmail}`} className={linkClass}>
    {config.abuseEmail}
  </a>
);

const noticeContents = [
  "The exact URL or URLs where the content can be found, or the playback ID of the stream, recording or clip. A link to a website that embeds the player helps, but the stream URL or playback ID lets us act fastest.",
  "An explanation of why you consider the content illegal. For copyright and broadcast rights, name the work or broadcast and the rights holder.",
  "Your name and email address. You do not have to give them when you report child sexual abuse material.",
  "A statement that you send the notice in good faith and that the information and allegations in it are accurate and complete.",
];

const handling = [
  "We confirm receipt by email when you give an email address.",
  "A person reviews every notice promptly. A notice about a stream that is live now is treated as urgent and handled within minutes to hours.",
  "Depending on what we find, we stop individual streams, remove recordings and clips, or suspend the account.",
  "We tell you our decision and how you can contest it.",
  "We tell the affected customer which content we acted on, what we did, the facts and the legal or contractual ground for it, and how to appeal, unless the law or an authority prevents us.",
  "We report child sexual abuse material, and information about a threat to someone's life or safety, to law enforcement.",
];

const abuseHeroAccents = [
  {
    kind: "beam",
    x: 18,
    y: 40,
    width: "clamp(21rem, 41vw, 33rem)",
    height: "clamp(17rem, 29vw, 25rem)",
    rotate: -18,
    fill: "linear-gradient(140deg, rgba(95, 135, 215, 0.33), rgba(25, 33, 59, 0.23))",
    opacity: 0.53,
    radius: "44px",
  },
  {
    kind: "beam",
    x: 76,
    y: 30,
    width: "clamp(19rem, 36vw, 29rem)",
    height: "clamp(15rem, 25vw, 21rem)",
    rotate: 15,
    fill: "linear-gradient(152deg, rgba(62, 185, 242, 0.29), rgba(19, 25, 43, 0.19))",
    opacity: 0.49,
    radius: "41px",
  },
];

const Bullets = ({ items, dotClass = "bg-accent" }) => (
  <ul className="space-y-3">
    {items.map((item) => (
      <li key={item} className="flex items-start gap-3">
        <span className={`mt-[6px] h-2 w-2 rounded-full flex-shrink-0 ${dotClass}`} />
        <span>{item}</span>
      </li>
    ))}
  </ul>
);

const AbusePage = () => (
  <div className="pt-16">
    <MarketingHero
      seed="/abuse"
      eyebrow="Legal"
      title="Report Abuse & Copyright Infringement"
      description="How to notify us of illegal content or copyright infringement on FrameWorks, and what we do with your notice."
      align="center"
      accents={abuseHeroAccents}
    />

    <SectionDivider />

    <Section className="bg-brand-surface">
      <SectionContainer className="max-w-3xl space-y-12">
        <div className="flex flex-wrap gap-4 text-sm">
          {ABUSE_NOTICE_KINDS.map((kind) => (
            <a
              key={kind.id}
              href={abuseNoticeMailto(config.abuseEmail, kind.id)}
              className="font-medium text-primary underline underline-offset-4"
            >
              {kind.label}
            </a>
          ))}
        </div>

        <div className="space-y-4">
          <h2 className="text-xl font-semibold text-foreground">Where to send a notice</h2>
          <div className="space-y-4 text-sm leading-relaxed text-muted-foreground">
            <p>
              Send notices by email to <AbuseEmail />. The links above open your mail client with a
              template for each type of notice. We handle notices in English.
            </p>
            <p>
              Hosting providers, network operators and rights holders: contact us directly at{" "}
              <AbuseEmail /> for the fastest removal. Say in the notice whether the stream is live
              now.
            </p>
          </div>
        </div>

        <div className="space-y-4">
          <h2 className="text-xl font-semibold text-foreground">What a notice must contain</h2>
          <div className="space-y-4 text-sm leading-relaxed text-muted-foreground">
            <Bullets items={noticeContents} />
            <p>
              A notice with these details gives us actual knowledge of the content under Article 16
              of the EU Digital Services Act. If a notice lacks something we need to act, we ask you
              for it.
            </p>
            <p>
              Never send, attach or forward child sexual abuse material, not even to us. Describe
              what you saw and where. You can also report it to the police or to the national
              hotline in your country.
            </p>
          </div>
        </div>

        <div className="space-y-4">
          <h2 className="text-xl font-semibold text-foreground">What we do with a notice</h2>
          <div className="space-y-4 text-sm leading-relaxed text-muted-foreground">
            <Bullets items={handling} />
          </div>
        </div>

        <div className="space-y-4">
          <h2 className="text-xl font-semibold text-foreground">Repeat infringers</h2>
          <div className="space-y-4 text-sm leading-relaxed text-muted-foreground">
            <p>
              We terminate accounts that receive repeated valid notices. A notice is valid when our
              review confirms that the content was illegal or infringed someone&apos;s rights.
            </p>
            <p>
              A single valid notice can lead to termination for clear and serious violations, such
              as child sexual abuse material, terrorist content, or restreaming TV or sports
              channels without a license to redistribute them. A person whose account we terminate
              may not open a new one.
            </p>
          </div>
        </div>

        <div className="space-y-4">
          <h2 className="text-xl font-semibold text-foreground">Counter-notices and appeals</h2>
          <div className="space-y-4 text-sm leading-relaxed text-muted-foreground">
            <p>
              If we acted on your content and you believe we were wrong, for example because you
              hold a license or the content is lawful, reply to our decision email or write to{" "}
              <AbuseEmail /> within six months of the decision. Include your account email, the
              stream or playback ID, why the content is lawful or licensed with any evidence such as
              a license agreement, and a statement that you send the counter-notice in good faith
              and that it is accurate and complete.
            </p>
            <p>
              Where we can, someone who was not involved in the original decision reviews the
              appeal. If we find that the notice was unfounded, we restore the stream or account and
              tell the notifier. For copyright counter-notices, we may pass the substance of your
              counter-notice to the notifier so they can pursue the matter with you directly.
            </p>
            <p>
              If you sent a notice and disagree with our decision, reply to our decision email with
              your reasons. Either party keeps the right to take the matter to court.
            </p>
            <p>
              After a warning, we may stop processing notices from anyone who frequently sends
              notices that are manifestly unfounded.
            </p>
          </div>
        </div>

        <div className="space-y-4">
          <h2 className="text-xl font-semibold text-foreground">What this page does not cover</h2>
          <div className="space-y-4 text-sm leading-relaxed text-muted-foreground">
            <p>
              FrameWorks is also software that anyone can run on their own servers. We can only act
              on content that runs through the FrameWorks hosted platform. For a deployment we do
              not operate, contact its operator or their hosting provider.
            </p>
            <p>
              To report a security vulnerability, see{" "}
              <a href="/security" className={linkClass}>
                Security & Responsible Disclosure
              </a>
              . The rules for what customers may stream are in the{" "}
              <a href="/aup" className={linkClass}>
                Acceptable Use Policy
              </a>{" "}
              and the{" "}
              <a href="/terms" className={linkClass}>
                Terms of Service
              </a>
              .
            </p>
          </div>
        </div>
      </SectionContainer>
    </Section>

    <MarketingScrollProgress />
  </div>
);

export default AbusePage;
