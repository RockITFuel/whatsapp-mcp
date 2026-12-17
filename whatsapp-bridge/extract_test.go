package main

import (
	"testing"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

func TestExtractTextContent(t *testing.T) {
	tests := []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{
			name: "nil message",
			msg:  nil,
			want: "",
		},
		{
			name: "plain conversation",
			msg: &waProto.Message{
				Conversation: proto.String("Hallo wereld"),
			},
			want: "Hallo wereld",
		},
		{
			name: "extended text",
			msg: &waProto.Message{
				ExtendedTextMessage: &waProto.ExtendedTextMessage{
					Text: proto.String("Lang bericht"),
				},
			},
			want: "Lang bericht",
		},
		{
			name: "image with caption",
			msg: &waProto.Message{
				ImageMessage: &waProto.ImageMessage{
					Caption: proto.String("Graag ook een pin optie maken bij filters"),
				},
			},
			want: "Graag ook een pin optie maken bij filters",
		},
		{
			name: "image without caption",
			msg: &waProto.Message{
				ImageMessage: &waProto.ImageMessage{
					URL: proto.String("https://example.com/img.jpg"),
				},
			},
			want: "",
		},
		{
			name: "video with caption",
			msg: &waProto.Message{
				VideoMessage: &waProto.VideoMessage{
					Caption: proto.String("Schermopname van de bug"),
				},
			},
			want: "Schermopname van de bug",
		},
		{
			name: "document with caption",
			msg: &waProto.Message{
				DocumentMessage: &waProto.DocumentMessage{
					FileName: proto.String("rapport.pdf"),
					Caption:  proto.String("Zie bijlage pagina 2"),
				},
			},
			want: "Zie bijlage pagina 2",
		},
		{
			name: "ptv video note with caption",
			msg: &waProto.Message{
				PtvMessage: &waProto.VideoMessage{
					Caption: proto.String("Korte video-update"),
				},
			},
			want: "Korte video-update",
		},
		{
			name: "documentWithCaptionMessage envelope",
			msg: &waProto.Message{
				DocumentWithCaptionMessage: &waProto.FutureProofMessage{
					Message: &waProto.Message{
						DocumentMessage: &waProto.DocumentMessage{
							FileName: proto.String("factuur.pdf"),
							Caption:  proto.String("Bijschrift in DocumentWithCaptionMessage"),
						},
					},
				},
			},
			want: "Bijschrift in DocumentWithCaptionMessage",
		},
		{
			name: "ephemeralMessage wrapping image caption",
			msg: &waProto.Message{
				EphemeralMessage: &waProto.FutureProofMessage{
					Message: &waProto.Message{
						ImageMessage: &waProto.ImageMessage{
							Caption: proto.String("Verdwijnende foto met bijschrift"),
						},
					},
				},
			},
			want: "Verdwijnende foto met bijschrift",
		},
		{
			name: "viewOnceMessageV2 wrapping image caption",
			msg: &waProto.Message{
				ViewOnceMessageV2: &waProto.FutureProofMessage{
					Message: &waProto.Message{
						ImageMessage: &waProto.ImageMessage{
							Caption: proto.String("Eenmalige foto"),
						},
					},
				},
			},
			want: "Eenmalige foto",
		},
		{
			name: "nested ephemeral -> documentWithCaption -> document caption",
			msg: &waProto.Message{
				EphemeralMessage: &waProto.FutureProofMessage{
					Message: &waProto.Message{
						DocumentWithCaptionMessage: &waProto.FutureProofMessage{
							Message: &waProto.Message{
								DocumentMessage: &waProto.DocumentMessage{
									FileName: proto.String("nested.pdf"),
									Caption:  proto.String("Genest bijschrift"),
								},
							},
						},
					},
				},
			},
			want: "Genest bijschrift",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTextContent(tc.msg); got != tc.want {
				t.Fatalf("extractTextContent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractMediaInfoUnwrapsEnvelopes(t *testing.T) {
	t.Run("ephemeral image", func(t *testing.T) {
		msg := &waProto.Message{
			EphemeralMessage: &waProto.FutureProofMessage{
				Message: &waProto.Message{
					ImageMessage: &waProto.ImageMessage{
						URL: proto.String("https://example.com/ephemeral.jpg"),
					},
				},
			},
		}
		mediaType, _, url, _, _, _, _ := extractMediaInfo(msg)
		if mediaType != "image" || url != "https://example.com/ephemeral.jpg" {
			t.Fatalf("got (%q, %q), want (%q, %q)", mediaType, url, "image", "https://example.com/ephemeral.jpg")
		}
	})

	t.Run("documentWithCaptionMessage", func(t *testing.T) {
		msg := &waProto.Message{
			DocumentWithCaptionMessage: &waProto.FutureProofMessage{
				Message: &waProto.Message{
					DocumentMessage: &waProto.DocumentMessage{
						FileName: proto.String("contract.pdf"),
						URL:      proto.String("https://example.com/contract.pdf"),
					},
				},
			},
		}
		mediaType, filename, url, _, _, _, _ := extractMediaInfo(msg)
		if mediaType != "document" || filename != "contract.pdf" || url != "https://example.com/contract.pdf" {
			t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)", mediaType, filename, url, "document", "contract.pdf", "https://example.com/contract.pdf")
		}
	})

	t.Run("viewOnceMessageV2 video", func(t *testing.T) {
		msg := &waProto.Message{
			ViewOnceMessageV2: &waProto.FutureProofMessage{
				Message: &waProto.Message{
					VideoMessage: &waProto.VideoMessage{
						URL: proto.String("https://example.com/once.mp4"),
					},
				},
			},
		}
		mediaType, _, url, _, _, _, _ := extractMediaInfo(msg)
		if mediaType != "video" || url != "https://example.com/once.mp4" {
			t.Fatalf("got (%q, %q), want (%q, %q)", mediaType, url, "video", "https://example.com/once.mp4")
		}
	})

	t.Run("ptv message", func(t *testing.T) {
		msg := &waProto.Message{
			PtvMessage: &waProto.VideoMessage{
				URL: proto.String("https://example.com/ptv.mp4"),
			},
		}
		mediaType, _, url, _, _, _, _ := extractMediaInfo(msg)
		if mediaType != "video" || url != "https://example.com/ptv.mp4" {
			t.Fatalf("got (%q, %q), want (%q, %q)", mediaType, url, "video", "https://example.com/ptv.mp4")
		}
	})
}

func TestExtractReplyToIDUnwrapsEnvelopes(t *testing.T) {
	msg := &waProto.Message{
		EphemeralMessage: &waProto.FutureProofMessage{
			Message: &waProto.Message{
				ImageMessage: &waProto.ImageMessage{
					ContextInfo: &waProto.ContextInfo{
						StanzaID: proto.String("STANZA-123"),
					},
				},
			},
		},
	}
	if got := extractReplyToID(msg); got != "STANZA-123" {
		t.Fatalf("extractReplyToID() = %q, want %q", got, "STANZA-123")
	}
}
