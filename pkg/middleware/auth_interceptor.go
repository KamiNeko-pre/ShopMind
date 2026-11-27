package middleware

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"goshop/pkg/apperror"
	"goshop/pkg/jtoken"
)

type AuthInterceptor struct {
	ignoredMethods []string
}

func NewAuthInterceptor(ignoredMethods []string) *AuthInterceptor {
	return &AuthInterceptor{
		ignoredMethods: ignoredMethods,
	}
}

func (ai *AuthInterceptor) Unary() grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req interface{},
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (interface{}, error) {
		for _, m := range ai.ignoredMethods {
			if info.FullMethod == m {
				return handler(ctx, req)
			}
		}

		ctx, err := ai.authorize(ctx)
		if err != nil {
			return nil, apperror.ToGRPCStatus(err)
		}

		return handler(ctx, req)
	}
}

func (ai *AuthInterceptor) authorize(ctx context.Context) (context.Context, error) {
	m, ok := metadata.FromIncomingContext(ctx)
	if !ok || len(m["token"]) == 0 {
		return ctx, apperror.WrapMessage(apperror.ErrUnauthorized, nil, "missing token")
	}

	payload, err := jtoken.ValidateToken(m["token"][0])
	if err != nil || payload == nil {
		return ctx, apperror.Wrap(apperror.ErrUnauthorized, err)
	}

	tokenType, ok := payload["type"].(string)
	if !ok || tokenType != jtoken.AccessTokenType {
		return ctx, apperror.ErrUnauthorized
	}

	userID, ok := payload["id"].(string)
	if !ok || userID == "" {
		return ctx, apperror.ErrUnauthorized
	}

	role, _ := payload["role"].(string)
	ctx = context.WithValue(ctx, "userId", userID)
	ctx = context.WithValue(ctx, "role", role)

	return ctx, nil
}
