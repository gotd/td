package mtproto

import (
	"fmt"

	"github.com/gotd/td/bin"
)

// Hand-written types of the API schema used by the temporary key binding,
// so that mtproto does not import the generated tg package.
// They are checked against tg in bind_tl_test.go.

// errEncryptedMessageInvalid is tg.ErrEncryptedMessageInvalid.
const errEncryptedMessageInvalid = "ENCRYPTED_MESSAGE_INVALID"

const (
	authBindTempAuthKeyRequestTypeID = 0xcdd42a05
	boolFalseTypeID                  = 0xbc799737
	boolTrueTypeID                   = 0x997275b5
	helpGetNearestDCRequestTypeID    = 0x1fb33026
	nearestDCTypeID                  = 0x8e1a1775
)

// authBindTempAuthKeyRequest is tg.AuthBindTempAuthKeyRequest.
//
// auth.bindTempAuthKey#cdd42a05 perm_auth_key_id:long nonce:long
//
//	expires_at:int encrypted_message:bytes = Bool;
type authBindTempAuthKeyRequest struct {
	PermAuthKeyID    int64
	Nonce            int64
	ExpiresAt        int
	EncryptedMessage []byte
}

// TypeID returns TL type id.
func (*authBindTempAuthKeyRequest) TypeID() uint32 {
	return authBindTempAuthKeyRequestTypeID
}

// Encode implements bin.Encoder.
func (r *authBindTempAuthKeyRequest) Encode(b *bin.Buffer) error {
	if r == nil {
		return fmt.Errorf("can't encode auth.bindTempAuthKey#cdd42a05 as nil")
	}
	b.PutID(authBindTempAuthKeyRequestTypeID)
	b.PutLong(r.PermAuthKeyID)
	b.PutLong(r.Nonce)
	b.PutInt(r.ExpiresAt)
	b.PutBytes(r.EncryptedMessage)
	return nil
}

// boolBox is tg.BoolBox: boolFalse#bc799737 = Bool; boolTrue#997275b5 = Bool;
type boolBox struct {
	Value bool
}

// Decode implements bin.Decoder.
func (v *boolBox) Decode(b *bin.Buffer) error {
	if v == nil {
		return fmt.Errorf("unable to decode BoolBox to nil")
	}
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	switch id {
	case boolFalseTypeID:
		v.Value = false
	case boolTrueTypeID:
		v.Value = true
	default:
		return fmt.Errorf("unable to decode BoolClass: %w", bin.NewUnexpectedID(id))
	}
	return b.ConsumeID(id)
}

// helpGetNearestDCRequest is tg.HelpGetNearestDCRequest.
//
// help.getNearestDc#1fb33026 = NearestDc;
type helpGetNearestDCRequest struct{}

// TypeID returns TL type id.
func (*helpGetNearestDCRequest) TypeID() uint32 {
	return helpGetNearestDCRequestTypeID
}

// Encode implements bin.Encoder.
func (r *helpGetNearestDCRequest) Encode(b *bin.Buffer) error {
	if r == nil {
		return fmt.Errorf("can't encode help.getNearestDc#1fb33026 as nil")
	}
	b.PutID(helpGetNearestDCRequestTypeID)
	return nil
}

// nearestDC is tg.NearestDC.
//
// nearestDc#8e1a1775 country:string this_dc:int nearest_dc:int = NearestDc;
type nearestDC struct {
	Country   string
	ThisDC    int
	NearestDC int
}

// Decode implements bin.Decoder.
func (n *nearestDC) Decode(b *bin.Buffer) error {
	if n == nil {
		return fmt.Errorf("can't decode nearestDc#8e1a1775 to nil")
	}
	if err := b.ConsumeID(nearestDCTypeID); err != nil {
		return fmt.Errorf("unable to decode nearestDc#8e1a1775: %w", err)
	}
	{
		value, err := b.String()
		if err != nil {
			return fmt.Errorf("unable to decode nearestDc#8e1a1775: field country: %w", err)
		}
		n.Country = value
	}
	{
		value, err := b.Int()
		if err != nil {
			return fmt.Errorf("unable to decode nearestDc#8e1a1775: field this_dc: %w", err)
		}
		n.ThisDC = value
	}
	{
		value, err := b.Int()
		if err != nil {
			return fmt.Errorf("unable to decode nearestDc#8e1a1775: field nearest_dc: %w", err)
		}
		n.NearestDC = value
	}
	return nil
}
