// Notice templates for /abuse. There is no notice form backend: each template
// opens the reporter's mail client with the fields EU DSA Art. 16(2) requires,
// addressed to the abuse mailbox.

const GOOD_FAITH_STATEMENT =
  "I confirm in good faith that the information and allegations in this notice are accurate and complete.";

export const ABUSE_NOTICE_KINDS = [
  {
    id: "illegal",
    label: "Send an illegal content notice",
    subject: "Illegal content notice",
    fields: [
      "URL(s) or playback ID(s):",
      "Is the stream live right now? (yes/no):",
      "Why the content is illegal, and under which law or in which country:",
      "Your name:",
      "Your email:",
    ],
    statement: GOOD_FAITH_STATEMENT,
  },
  {
    id: "copyright",
    label: "Send a copyright or broadcast rights notice",
    subject: "Copyright notice",
    fields: [
      "URL(s) or playback ID(s):",
      "Is the stream live right now? (yes/no):",
      "The work or broadcast that is infringed:",
      "The rights holder, and your relationship to them:",
      "Why the use is not licensed:",
      "Your name:",
      "Your email:",
    ],
    statement: `${GOOD_FAITH_STATEMENT} I believe the use described is not authorized by the rights holder, its agent or the law.`,
  },
  {
    id: "csam",
    label: "Report child sexual abuse material",
    subject: "Child sexual abuse material report",
    fields: [
      "URL(s) or playback ID(s):",
      "Is the stream live right now? (yes/no):",
      "What you saw (describe it; do not attach or forward the material):",
      "Your name and email (optional for this type of report):",
    ],
    statement: GOOD_FAITH_STATEMENT,
  },
];

export const abuseNoticeKind = (id) => ABUSE_NOTICE_KINDS.find((kind) => kind.id === id);

export function abuseNoticeBody(kind) {
  return [...kind.fields.flatMap((field) => [field, ""]), kind.statement, ""].join("\n");
}

// mailto: link with the notice subject and body prefilled. encodeURIComponent
// keeps line breaks as %0A, which mail clients turn back into lines.
export function abuseNoticeMailto(abuseEmail, id) {
  const kind = abuseNoticeKind(id);
  if (!kind) {
    throw new Error(`unknown abuse notice kind ${id}`);
  }
  const subject = encodeURIComponent(kind.subject);
  const body = encodeURIComponent(abuseNoticeBody(kind));
  return `mailto:${abuseEmail}?subject=${subject}&body=${body}`;
}
